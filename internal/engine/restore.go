package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3fs"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3x"
)

// Conflict modes for restores.
const (
	ConflictOverwrite = "overwrite"
	ConflictSkip      = "skip"
	ConflictIfDiff    = "ifdiff"
)

// RestoreParams describe a restore.
type RestoreParams struct {
	SnapshotID   string   `json:"snapshotId"`
	Base         string   `json:"base"`  // encoded directory path inside the snapshot (selection root)
	Items        []string `json:"items"` // encoded entry names in Base (empty = all of Base) or encoded paths relative to Base
	TargetBucket int64    `json:"targetBucket"`
	TargetPrefix string   `json:"targetPrefix"`
	Conflict     string   `json:"conflict"`
	DryRun       bool     `json:"dryRun"`
	VerifyAfter  bool     `json:"verifyAfter"`
	RestoreTags  bool     `json:"restoreTags"`
	Parallelism  int      `json:"parallelism"`
}

// RestoreResult summarizes a restore.
type RestoreResult struct {
	Files           int64    `json:"files"`
	Bytes           int64    `json:"bytes"`
	Uploaded        int64    `json:"uploaded"`
	UploadedBytes   int64    `json:"uploadedBytes"`
	Skipped         int64    `json:"skipped"`
	Existing        int64    `json:"existing"`
	Failed          int64    `json:"failed"`
	Verified        int64    `json:"verified"`
	Markers         int64    `json:"markers"`
	FailedPaths     []string `json:"failedPaths,omitempty"`
	DryRun          bool     `json:"dryRun"`
	DurationSeconds int64    `json:"durationSeconds"`
}

// RestoreProgress is the live state of a restore.
type RestoreProgress struct {
	Files, Bytes, Done, DoneBytes, Failed atomic.Int64
}

// RestoreTarget is the destination of a restore.
type RestoreTarget struct {
	Client *s3.Client
	Compat bool
	Bucket string
}

type restoreTask struct {
	file    fs.File // nil for folder markers
	encPath string  // path relative to snapshot root (for retry)
	key     string
	meta    *s3fs.ObjMeta
}

// NormalizeTargetPrefix returns "" or a prefix ending in "/".
func NormalizeTargetPrefix(p string) string { return s3fs.NormalizePrefix(p) }

// Restore writes the selection to the target bucket.
func Restore(ctx context.Context, rep repo.Repository, p RestoreParams, tgt RestoreTarget, prog *RestoreProgress, log Logger) (*RestoreResult, error) {
	start := time.Now()
	m, err := LoadSnapshot(ctx, rep, p.SnapshotID)
	if err != nil {
		return nil, err
	}
	baseEntry, baseSegs, err := Resolve(ctx, rep, m, p.Base)
	if err != nil {
		return nil, err
	}
	baseDir, ok := baseEntry.(fs.Directory)
	if !ok {
		return nil, errors.New("Restore-Basis ist kein Verzeichnis")
	}
	prefix := NormalizeTargetPrefix(p.TargetPrefix)
	if p.Conflict == "" {
		p.Conflict = ConflictSkip
	}
	par := p.Parallelism
	if par <= 0 {
		par = 8
	}
	res := &RestoreResult{DryRun: p.DryRun}
	var failMu sync.Mutex
	fail := func(t restoreTask, err error) {
		res.Failed++
		prog.Failed.Add(1)
		// store paths relative to the restore base so a retry can reuse Base/TargetPrefix
		if segs := strings.Split(t.encPath, "/"); len(segs) > len(baseSegs) {
			failMu.Lock()
			if len(res.FailedPaths) < 1000 {
				res.FailedPaths = append(res.FailedPaths, strings.Join(segs[len(baseSegs):], "/"))
			}
			failMu.Unlock()
		}
		log("error", fmt.Sprintf("%s: %v", t.key, err))
	}

	tasks := make(chan restoreTask, par*4)
	var walkErr error
	go func() {
		defer close(tasks)
		walkErr = walkSelection(ctx, baseDir, baseSegs, p.Items, prefix, func(t restoreTask) error {
			prog.Files.Add(1)
			if t.file != nil {
				prog.Bytes.Add(t.file.Size())
			}
			select {
			case tasks <- t:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	up := &s3x.Uploader{Client: tgt.Client, Compat: tgt.Compat}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := 0; i < par; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range tasks {
				outcome, n, err := restoreOne(ctx, up, tgt, t, p)
				mu.Lock()
				res.Files++
				if t.file != nil {
					res.Bytes += t.file.Size()
				} else {
					res.Markers++
				}
				switch {
				case err != nil:
					fail(t, err)
				case outcome == "skipped":
					res.Skipped++
					res.Existing++
				case outcome == "exists":
					res.Existing++
				case outcome == "uploaded" || outcome == "verified":
					res.Uploaded++
					res.UploadedBytes += n
					if outcome == "verified" {
						res.Verified++
					}
				}
				mu.Unlock()
				prog.Done.Add(1)
				prog.DoneBytes.Add(n)
			}
		}()
	}
	wg.Wait()
	res.DurationSeconds = int64(time.Since(start).Seconds())
	sort.Strings(res.FailedPaths)
	if ctx.Err() != nil {
		return res, context.Canceled
	}
	if walkErr != nil {
		return res, walkErr
	}
	return res, nil
}

func restoreOne(ctx context.Context, up *s3x.Uploader, tgt RestoreTarget, t restoreTask, p RestoreParams) (string, int64, error) {
	if !utf8.ValidString(t.key) || len(t.key) > 1024 || t.key == "" {
		return "", 0, errors.New("ungültiger Ziel-Key")
	}
	var size int64
	if t.file != nil {
		size = t.file.Size()
	}
	exists := false
	if p.Conflict != ConflictOverwrite || p.DryRun {
		h, err := tgt.Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(tgt.Bucket), Key: aws.String(t.key)})
		switch {
		case err == nil:
			exists = true
			if p.Conflict == ConflictSkip {
				return "skipped", 0, nil
			}
			if p.Conflict == ConflictIfDiff && aws.ToInt64(h.ContentLength) == size && t.meta != nil && t.meta.ETag != "" &&
				strings.Trim(aws.ToString(h.ETag), `"`) == strings.Trim(t.meta.ETag, `"`) {
				return "skipped", 0, nil
			}
		case IsNotFound(err):
		default:
			return "", 0, fmt.Errorf("HEAD Ziel: %w", err)
		}
	}
	if p.DryRun {
		if exists {
			return "exists", 0, nil
		}
		return "planned", 0, nil
	}
	var r io.Reader = bytes.NewReader(nil)
	if t.file != nil {
		fr, err := t.file.Open(ctx)
		if err != nil {
			return "", 0, fmt.Errorf("aus Repository lesen: %w", err)
		}
		defer fr.Close()
		r = fr
	}
	put, err := up.Put(ctx, tgt.Bucket, t.key, r, size, objectMeta(t.meta, p.RestoreTags))
	if err != nil {
		return "", 0, err
	}
	if p.VerifyAfter {
		sum, n, err := s3x.ReadbackSHA256(ctx, tgt.Client, tgt.Bucket, t.key)
		if err != nil {
			return "", size, fmt.Errorf("Prüf-Download: %w", err)
		}
		if n != size || !bytes.Equal(sum, put.SHA256) {
			return "", size, errors.New("Prüfung nach Restore fehlgeschlagen: Inhalt weicht ab")
		}
		return "verified", size, nil
	}
	return "uploaded", size, nil
}

func objectMeta(m *s3fs.ObjMeta, tags bool) s3x.ObjectMeta {
	if m == nil {
		return s3x.ObjectMeta{}
	}
	om := s3x.ObjectMeta{ContentType: m.ContentType, CacheControl: m.CacheControl, ContentDisposition: m.ContentDisposition,
		ContentEncoding: m.ContentEncoding, ContentLanguage: m.ContentLanguage, Expires: m.Expires, UserMeta: m.UserMeta}
	if tags && len(m.Tags) > 0 {
		v := url.Values{}
		for k, val := range m.Tags {
			v.Set(k, val)
		}
		om.Tagging = v.Encode()
	}
	return om
}

// IsNotFound reports whether an S3 error means "object does not exist".
func IsNotFound(err error) bool {
	var nf *types.NotFound
	var nsk *types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nsk) {
		return true
	}
	var ae smithy.APIError
	if errors.As(err, &ae) && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchKey") {
		return true
	}
	var re *smithyhttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound
}

// walkSelection enumerates files (and folder markers) of the selection.
func walkSelection(ctx context.Context, base fs.Directory, baseSegs, items []string, prefix string, emit func(restoreTask) error) error {
	sc, err := s3fs.ReadSidecar(ctx, base)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return walkDir(ctx, base, baseSegs, prefix, emit)
	}
	for _, it := range items {
		segs, err := s3fs.SplitPath(it)
		if err != nil || len(segs) == 0 {
			return fmt.Errorf("ungültige Auswahl %q", it)
		}
		parent, psc := base, sc
		for i, s := range segs[:len(segs)-1] {
			c, err := parent.Child(ctx, s)
			if err != nil {
				return fmt.Errorf("%q: %w", it, err)
			}
			d, ok := c.(fs.Directory)
			if !ok {
				return fmt.Errorf("%q: kein Verzeichnis", strings.Join(segs[:i+1], "/"))
			}
			parent = d
			if psc, err = s3fs.ReadSidecar(ctx, d); err != nil {
				return err
			}
		}
		last := segs[len(segs)-1]
		c, err := parent.Child(ctx, last)
		if err != nil {
			return fmt.Errorf("%q: %w", it, err)
		}
		rel, err := s3fs.DecodePath(segs)
		if err != nil {
			return err
		}
		full := append(append([]string{}, baseSegs...), segs...)
		switch e := c.(type) {
		case fs.Directory:
			if err := walkDir(ctx, e, full, prefix+rel+"/", emit); err != nil {
				return err
			}
		case fs.File:
			var meta *s3fs.ObjMeta
			if psc != nil {
				meta = psc.Objects[last]
			}
			if err := emit(restoreTask{file: e, encPath: strings.Join(full, "/"), key: prefix + rel, meta: meta}); err != nil {
				return err
			}
		}
	}
	return nil
}

// walkDir emits all files below d; keyPrefix is the target key prefix for d's children.
func walkDir(ctx context.Context, d fs.Directory, segs []string, keyPrefix string, emit func(restoreTask) error) error {
	sc, err := s3fs.ReadSidecar(ctx, d)
	if err != nil {
		return err
	}
	if sc != nil && sc.Marker != nil && keyPrefix != "" {
		if err := emit(restoreTask{encPath: strings.Join(segs, "/"), key: keyPrefix, meta: sc.Marker}); err != nil {
			return err
		}
	}
	return fs.IterateEntries(ctx, d, func(ctx context.Context, c fs.Entry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := c.Name()
		if name == s3fs.SidecarName {
			return nil
		}
		dec, err := s3fs.DecodeSegment(name)
		if err != nil {
			return fmt.Errorf("ungültiger Eintrag %q im Snapshot: %w", name, err)
		}
		child := append(append([]string{}, segs...), name)
		switch e := c.(type) {
		case fs.Directory:
			return walkDir(ctx, e, child, keyPrefix+dec+"/", emit)
		case fs.File:
			var meta *s3fs.ObjMeta
			if sc != nil {
				meta = sc.Objects[name]
			}
			return emit(restoreTask{file: e, encPath: strings.Join(child, "/"), key: keyPrefix + dec, meta: meta})
		}
		return nil
	})
}

// WriteTarGz streams the selection as a gzip-compressed tar archive. Entry names are
// made safe for local extraction (no absolute paths, no "..", no control characters).
func WriteTarGz(ctx context.Context, rep repo.Repository, m *snapshot.Manifest, base string, items []string, w io.Writer) error {
	baseEntry, baseSegs, err := Resolve(ctx, rep, m, base)
	if err != nil {
		return err
	}
	baseDir, ok := baseEntry.(fs.Directory)
	if !ok {
		return errors.New("not a directory")
	}
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	n := len(baseSegs)
	err = walkSelection(ctx, baseDir, baseSegs, items, "", func(t restoreTask) error {
		if t.file == nil {
			return nil
		}
		segs := strings.Split(t.encPath, "/")[n:]
		name := path.Clean(s3fs.SafeTarName(segs))
		if name == "." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") {
			return fmt.Errorf("unsicherer Name im Archiv: %q", name)
		}
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: t.file.Size(), ModTime: t.file.ModTime(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		r, err := t.file.Open(ctx)
		if err != nil {
			return err
		}
		defer r.Close()
		_, err = io.CopyN(tw, r, t.file.Size())
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// OpenFile opens a single file of a snapshot for download.
func OpenFile(ctx context.Context, rep repo.Repository, m *snapshot.Manifest, encPath string) (fs.Reader, fs.File, *s3fs.ObjMeta, error) {
	e, segs, err := Resolve(ctx, rep, m, encPath)
	if err != nil {
		return nil, nil, nil, err
	}
	f, ok := e.(fs.File)
	if !ok || len(segs) == 0 || segs[len(segs)-1] == s3fs.SidecarName {
		return nil, nil, nil, errors.New("kein Objekt")
	}
	var meta *s3fs.ObjMeta
	parent, _, err := Resolve(ctx, rep, m, strings.Join(segs[:len(segs)-1], "/"))
	if err == nil {
		if d, ok := parent.(fs.Directory); ok {
			if sc, _ := s3fs.ReadSidecar(ctx, d); sc != nil {
				meta = sc.Objects[segs[len(segs)-1]]
			}
		}
	}
	r, err := f.Open(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	return r, f, meta, nil
}
