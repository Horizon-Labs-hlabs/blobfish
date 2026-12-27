package s3fs

import (
	"context"
	"crypto/md5" //nolint:gosec // used to verify S3 ETags (transfer integrity), not for security
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/kopia/kopia/fs"
)

// Stats counts S3 requests issued while snapshotting.
type Stats struct {
	Lists      atomic.Int64
	Heads      atomic.Int64
	Gets       atomic.Int64
	TagReads   atomic.Int64
	BytesRead  atomic.Int64
	Objects    atomic.Int64
	Bytes      atomic.Int64 // sum of listed object sizes
	Dirs       atomic.Int64
	Excluded   atomic.Int64
	MetaErrors atomic.Int64 // objects whose metadata (HEAD/tags) could not be read
	Changed    atomic.Int64 // objects replaced between listing and reading (HTTP 412)
	Resumed    atomic.Int64 // interrupted transfers resumed at the last byte read
}

// Options configure the S3 source tree.
type Options struct {
	Client     *s3.Client
	Bucket     string
	Prefix     string // "" or ending with "/"
	Includes   []string
	Excludes   []string
	BackupTags bool
	Compat     bool
	HeadPar    int
	Stats      *Stats
	Prev       fs.Directory // root of the previous snapshot (optional, enables metadata reuse)
	Logf       func(level, msg string)

	inc, exc []*glob
}

// NormalizePrefix turns a user supplied prefix into "" or "dir/".
func NormalizePrefix(p string) string {
	p = strings.TrimLeft(p, "/")
	if p != "" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

// NewRoot returns the root directory of the S3 tree.
func NewRoot(o *Options) (fs.Directory, error) {
	if o.Stats == nil {
		o.Stats = &Stats{}
	}
	if o.HeadPar <= 0 {
		o.HeadPar = 16
	}
	if o.Logf == nil {
		o.Logf = func(string, string) {}
	}
	o.Prefix = NormalizePrefix(o.Prefix)
	for _, p := range o.Includes {
		g, err := compileGlob(p)
		if err != nil {
			return nil, err
		}
		o.inc = append(o.inc, g)
	}
	for _, p := range o.Excludes {
		g, err := compileGlob(p)
		if err != nil {
			return nil, err
		}
		o.exc = append(o.exc, g)
	}
	return &dir{o: o, prefix: o.Prefix, name: "/", prev: o.Prev}, nil
}

// ---------- sidecar metadata ----------

// ObjMeta is the S3 metadata of one object, stored in the directory sidecar.
type ObjMeta struct {
	Key                string            `json:"k"`
	Size               int64             `json:"s"`
	ETag               string            `json:"e,omitempty"`
	LastModified       time.Time         `json:"lm"`
	ContentType        string            `json:"ct,omitempty"`
	CacheControl       string            `json:"cc,omitempty"`
	ContentDisposition string            `json:"cd,omitempty"`
	ContentEncoding    string            `json:"ce,omitempty"`
	ContentLanguage    string            `json:"cl,omitempty"`
	Expires            *time.Time        `json:"exp,omitempty"`
	StorageClass       string            `json:"sc,omitempty"`
	UserMeta           map[string]string `json:"um,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
	// MetaMissing marks metadata that could not be read; the next run fetches it again
	// instead of carrying the gap forward.
	MetaMissing bool `json:"mm,omitempty"`
}

// Sidecar is the per-directory metadata document.
type Sidecar struct {
	V       int                 `json:"v"`
	Bucket  string              `json:"bucket"`
	Prefix  string              `json:"prefix"`
	Marker  *ObjMeta            `json:"marker,omitempty"` // "folder/" marker object
	Objects map[string]*ObjMeta `json:"objects"`          // by encoded entry name
}

// ReadSidecar reads the sidecar of a snapshot directory (nil if absent).
func ReadSidecar(ctx context.Context, d fs.Directory) (*Sidecar, error) {
	if d == nil {
		return nil, nil
	}
	e, err := d.Child(ctx, SidecarName)
	if err != nil {
		if errors.Is(err, fs.ErrEntryNotFound) {
			return nil, nil
		}
		return nil, err
	}
	f, ok := e.(fs.File)
	if !ok {
		return nil, nil
	}
	r, err := f.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var sc Sidecar
	if err := json.NewDecoder(io.LimitReader(r, 512<<20)).Decode(&sc); err != nil {
		return nil, fmt.Errorf("sidecar: %w", err)
	}
	return &sc, nil
}

// ---------- directory ----------

type dir struct {
	o      *Options
	prefix string
	name   string
	prev   fs.Directory

	once    sync.Once
	entries []fs.Entry
	err     error
}

func (d *dir) Name() string                     { return d.name }
func (d *dir) Size() int64                      { return 0 }
func (d *dir) Mode() os.FileMode                { return os.ModeDir | 0o755 }
func (d *dir) ModTime() time.Time               { return time.Unix(0, 0).UTC() }
func (d *dir) IsDir() bool                      { return true }
func (d *dir) Sys() any                         { return nil }
func (d *dir) Owner() fs.OwnerInfo              { return fs.OwnerInfo{} }
func (d *dir) Device() fs.DeviceInfo            { return fs.DeviceInfo{} }
func (d *dir) LocalFilesystemPath() string      { return "" }
func (d *dir) Close()                           {}
func (d *dir) SupportsMultipleIterations() bool { return true }

func (d *dir) Child(ctx context.Context, name string) (fs.Entry, error) {
	if err := d.load(ctx); err != nil {
		return nil, err
	}
	i := sort.Search(len(d.entries), func(i int) bool { return d.entries[i].Name() >= name })
	if i < len(d.entries) && d.entries[i].Name() == name {
		return d.entries[i], nil
	}
	return nil, fs.ErrEntryNotFound
}

func (d *dir) Iterate(ctx context.Context) (fs.DirectoryIterator, error) {
	if err := d.load(ctx); err != nil {
		return nil, err
	}
	return &iter{entries: d.entries}, nil
}

type iter struct {
	entries []fs.Entry
	i       int
}

func (it *iter) Next(context.Context) (fs.Entry, error) {
	if it.i >= len(it.entries) {
		return nil, nil
	}
	e := it.entries[it.i]
	it.i++
	return e, nil
}

func (it *iter) Close() {}

func (d *dir) load(ctx context.Context) error {
	d.once.Do(func() { d.err = d.list(ctx) })
	return d.err
}

func (d *dir) rel(key string) string { return strings.TrimPrefix(key, d.o.Prefix) }

func (d *dir) excluded(rel string, isDir bool) bool {
	for _, g := range d.o.exc {
		if g.match(rel) || (isDir && g.match(rel+"/")) {
			return true
		}
	}
	if !isDir && len(d.o.inc) > 0 {
		for _, g := range d.o.inc {
			if g.match(rel) {
				return false
			}
		}
		return true
	}
	return false
}

type listedObj struct {
	seg  string
	meta *ObjMeta
}

func (d *dir) list(ctx context.Context) error {
	o := d.o
	var objs []listedObj
	var subdirs []string
	var marker *ObjMeta
	p := s3.NewListObjectsV2Paginator(o.Client, &s3.ListObjectsV2Input{
		Bucket:    aws.String(o.Bucket),
		Prefix:    aws.String(d.prefix),
		Delimiter: aws.String("/"),
	})
	for p.HasMorePages() {
		o.Stats.Lists.Add(1)
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list s3://%s/%s: %w", o.Bucket, d.prefix, err)
		}
		for _, cp := range page.CommonPrefixes {
			full := aws.ToString(cp.Prefix)
			if d.excluded(d.rel(strings.TrimSuffix(full, "/")), true) {
				o.Stats.Excluded.Add(1)
				continue
			}
			subdirs = append(subdirs, strings.TrimSuffix(strings.TrimPrefix(full, d.prefix), "/"))
		}
		for _, c := range page.Contents {
			key := aws.ToString(c.Key)
			m := &ObjMeta{Key: key, Size: aws.ToInt64(c.Size), ETag: aws.ToString(c.ETag), LastModified: aws.ToTime(c.LastModified).UTC(), StorageClass: string(c.StorageClass)}
			if key == d.prefix {
				if d.prefix != "" {
					marker = m
				}
				continue
			}
			if d.excluded(d.rel(key), false) {
				o.Stats.Excluded.Add(1)
				continue
			}
			objs = append(objs, listedObj{seg: strings.TrimPrefix(key, d.prefix), meta: m})
		}
	}

	sc := &Sidecar{V: 1, Bucket: o.Bucket, Prefix: d.prefix, Marker: marker, Objects: map[string]*ObjMeta{}}
	prevSC, err := ReadSidecar(ctx, d.prev)
	if err != nil {
		o.Logf("warn", fmt.Sprintf("previous metadata for %q unreadable, re-reading from S3: %v", d.prefix, err))
		prevSC = nil
	}

	dirNames := map[string]bool{}
	var entries []fs.Entry
	for _, s := range subdirs {
		n := EncodeSegment(s)
		dirNames[n] = true
		var prevChild fs.Directory
		if d.prev != nil {
			if e, err := d.prev.Child(ctx, n); err == nil {
				prevChild, _ = e.(fs.Directory)
			}
		}
		entries = append(entries, &dir{o: o, prefix: d.prefix + s + "/", name: n, prev: prevChild})
		o.Stats.Dirs.Add(1)
	}

	var needMeta []*ObjMeta
	for _, ob := range objs {
		n := EncodeSegment(ob.seg)
		if dirNames[n] {
			n += collisionSuffix
		}
		if pm := prevMeta(prevSC, n); pm != nil && !pm.MetaMissing && pm.ETag == ob.meta.ETag && pm.Size == ob.meta.Size && pm.LastModified.Equal(ob.meta.LastModified) {
			copyMeta(ob.meta, pm)
		} else {
			needMeta = append(needMeta, ob.meta)
		}
		sc.Objects[n] = ob.meta
		entries = append(entries, &file{o: o, name: n, meta: ob.meta, mtime: cacheMTime(ob.meta)})
		o.Stats.Objects.Add(1)
		o.Stats.Bytes.Add(ob.meta.Size)
	}
	if marker != nil {
		if prevSC != nil && prevSC.Marker != nil && !prevSC.Marker.MetaMissing && prevSC.Marker.ETag == marker.ETag && prevSC.Marker.LastModified.Equal(marker.LastModified) {
			copyMeta(marker, prevSC.Marker)
		} else {
			needMeta = append(needMeta, marker)
		}
	}
	if err := d.fetchMeta(ctx, needMeta); err != nil {
		return err
	}

	data, err := json.Marshal(sc)
	if err != nil {
		return err
	}
	entries = append(entries, newMemFile(SidecarName, data))
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	d.entries = entries
	return nil
}

func prevMeta(sc *Sidecar, name string) *ObjMeta {
	if sc == nil {
		return nil
	}
	return sc.Objects[name]
}

func copyMeta(dst, src *ObjMeta) {
	dst.ContentType, dst.CacheControl, dst.ContentDisposition = src.ContentType, src.CacheControl, src.ContentDisposition
	dst.ContentEncoding, dst.ContentLanguage, dst.Expires = src.ContentEncoding, src.ContentLanguage, src.Expires
	dst.UserMeta, dst.Tags = src.UserMeta, src.Tags
}

// fetchMeta issues HEAD (and optionally tagging) requests for new/changed objects in parallel.
func (d *dir) fetchMeta(ctx context.Context, metas []*ObjMeta) error {
	if len(metas) == 0 {
		return nil
	}
	o := d.o
	sem := make(chan struct{}, o.HeadPar)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, m := range metas {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(m *ObjMeta) {
			defer func() { <-sem; wg.Done() }()
			o.Stats.Heads.Add(1)
			h, err := o.Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(o.Bucket), Key: aws.String(m.Key)})
			if err != nil {
				// Object may have been deleted since listing (the data read reports that), or the
				// endpoint is overloaded even after retries. Either way the metadata is missing:
				// flag it so the run ends with a warning and the next run fetches it again.
				m.MetaMissing = true
				o.Stats.MetaErrors.Add(1)
				o.Logf("warn", fmt.Sprintf("HEAD %q failed: %v", m.Key, err))
				return
			}
			m.ContentType = aws.ToString(h.ContentType)
			m.CacheControl = aws.ToString(h.CacheControl)
			m.ContentDisposition = aws.ToString(h.ContentDisposition)
			m.ContentEncoding = aws.ToString(h.ContentEncoding)
			m.ContentLanguage = aws.ToString(h.ContentLanguage)
			if es := aws.ToString(h.ExpiresString); es != "" {
				if t, err := http.ParseTime(es); err == nil {
					t = t.UTC()
					m.Expires = &t
				}
			}
			if len(h.Metadata) > 0 {
				m.UserMeta = h.Metadata
			}
			if o.BackupTags {
				o.Stats.TagReads.Add(1)
				t, err := o.Client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(o.Bucket), Key: aws.String(m.Key)})
				if err != nil {
					m.MetaMissing = true
					o.Stats.MetaErrors.Add(1)
					o.Logf("warn", fmt.Sprintf("tags of %q unreadable: %v", m.Key, err))
				} else if len(t.TagSet) > 0 {
					m.Tags = map[string]string{}
					for _, tg := range t.TagSet {
						m.Tags[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
					}
				}
			}
		}(m)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if firstErr == nil && ctx.Err() != nil {
		firstErr = ctx.Err()
	}
	return firstErr
}

// ---------- file ----------

type file struct {
	o     *Options
	name  string
	meta  *ObjMeta
	mtime time.Time
}

// cacheMTime derives the modification time presented to kopia. S3's LastModified only has
// one-second resolution, so an object overwritten within the same second with the same size
// would look unchanged to kopia's metadata cache. Folding the ETag into the sub-second part
// makes every content change visible while unchanged objects still match exactly.
func cacheMTime(m *ObjMeta) time.Time {
	h := sha256.Sum256([]byte(m.ETag))
	ns := int64(binary.BigEndian.Uint32(h[:4]) % 1_000_000_000)
	return time.Unix(m.LastModified.Unix(), ns).UTC()
}

func (f *file) Name() string                { return f.name }
func (f *file) Size() int64                 { return f.meta.Size }
func (f *file) Mode() os.FileMode           { return 0o644 }
func (f *file) ModTime() time.Time          { return f.mtime }
func (f *file) IsDir() bool                 { return false }
func (f *file) Sys() any                    { return nil }
func (f *file) Owner() fs.OwnerInfo         { return fs.OwnerInfo{} }
func (f *file) Device() fs.DeviceInfo       { return fs.DeviceInfo{} }
func (f *file) LocalFilesystemPath() string { return "" }
func (f *file) Close()                      {}

func (f *file) Open(ctx context.Context) (fs.Reader, error) {
	return &reader{ctx: ctx, f: f}, nil
}

// simpleETag reports whether the ETag is a plain MD5 (non-multipart upload).
func simpleETag(etag string) (string, bool) {
	e := strings.Trim(etag, `"`)
	if len(e) != 32 {
		return "", false
	}
	if _, err := hex.DecodeString(e); err != nil {
		return "", false
	}
	return strings.ToLower(e), true
}

type reader struct {
	ctx      context.Context
	f        *file
	body     io.ReadCloser
	pos      int64
	md5      hash.Hash // non-nil only while reading sequentially from offset 0
	md5x     string
	failures int // consecutive interrupted transfers without progress
}

// Interrupted transfers (connection reset, HTTP/2 stream cancelled by a proxy, …) are
// resumed with a ranged GET from the last byte received. If-Match pins the object
// version, so the resumed bytes belong to the same object; the MD5 check over the whole
// stream still applies.
const (
	maxResume     = 8
	resumeBackoff = time.Second
)

// ErrChanged indicates the object was replaced or deleted between listing and reading.
var ErrChanged = errors.New("object changed after it was listed")

// ErrSizeMismatch indicates the object changed while it was being read.
var ErrSizeMismatch = errors.New("object size differs from listing (object modified during backup?)")

func (r *reader) open() error {
	o := r.f.o
	in := &s3.GetObjectInput{Bucket: aws.String(o.Bucket), Key: aws.String(r.f.meta.Key)}
	if r.pos > 0 {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-", r.pos))
	}
	if !o.Compat && r.f.meta.ETag != "" {
		in.IfMatch = aws.String(r.f.meta.ETag) // fail fast if the object was replaced after listing
	}
	o.Stats.Gets.Add(1)
	o.Logf("debug", fmt.Sprintf("GET %q (offset %d)", r.f.meta.Key, r.pos))
	out, err := o.Client.GetObject(r.ctx, in)
	if err != nil {
		var re interface{ HTTPStatusCode() int }
		if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed {
			o.Stats.Changed.Add(1)
			return fmt.Errorf("%q: %w (written to concurrently, e.g. by an application using the bucket) – not part of this snapshot, the next run backs it up: %w", r.f.meta.Key, ErrChanged, err)
		}
		return fmt.Errorf("GET %q: %w", r.f.meta.Key, err)
	}
	r.body = out.Body
	if r.pos == 0 {
		if x, ok := simpleETag(r.f.meta.ETag); ok {
			r.md5, r.md5x = md5.New(), x //nolint:gosec // S3 ETag, transfer integrity
		}
	}
	return nil
}

func (r *reader) Read(p []byte) (int, error) {
	if r.pos >= r.f.meta.Size {
		if r.body != nil {
			// ensure the server has no extra bytes
			var one [1]byte
			if n, _ := r.body.Read(one[:]); n > 0 {
				return 0, ErrSizeMismatch
			}
		}
		return 0, io.EOF
	}
	if r.body == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	n, err := r.body.Read(p)
	if n > 0 {
		if r.md5 != nil {
			r.md5.Write(p[:n])
		}
		r.pos += int64(n)
		r.f.o.Stats.BytesRead.Add(int64(n))
		r.failures = 0
	}
	if err != nil && !errors.Is(err, io.EOF) && r.ctx.Err() == nil && r.failures < maxResume {
		// transfer interrupted: resume at r.pos on the next Read
		r.failures++
		r.f.o.Stats.Resumed.Add(1)
		r.f.o.Logf("debug", fmt.Sprintf("GET %q interrupted at byte %d (%v), resuming (%d/%d)", r.f.meta.Key, r.pos, err, r.failures, maxResume))
		r.body.Close()
		r.body = nil
		select {
		case <-time.After(resumeBackoff * time.Duration(1<<(r.failures-1))):
		case <-r.ctx.Done():
			return n, r.ctx.Err()
		}
		if n > 0 {
			return n, nil
		}
		return r.Read(p)
	}
	if errors.Is(err, io.EOF) {
		if r.pos != r.f.meta.Size {
			return n, ErrSizeMismatch
		}
		if r.md5 != nil && hex.EncodeToString(r.md5.Sum(nil)) != r.md5x {
			return n, fmt.Errorf("GET %q: MD5 does not match ETag (transfer corruption)", r.f.meta.Key)
		}
		return n, io.EOF
	}
	if err == nil && r.pos == r.f.meta.Size && r.md5 != nil {
		if hex.EncodeToString(r.md5.Sum(nil)) != r.md5x {
			return n, fmt.Errorf("GET %q: MD5 does not match ETag (transfer corruption)", r.f.meta.Key)
		}
		r.md5 = nil
	}
	return n, err
}

func (r *reader) Seek(offset int64, whence int) (int64, error) {
	var np int64
	switch whence {
	case io.SeekStart:
		np = offset
	case io.SeekCurrent:
		np = r.pos + offset
	case io.SeekEnd:
		np = r.f.meta.Size + offset
	}
	if np < 0 {
		return 0, errors.New("negative seek")
	}
	if np != r.pos {
		if r.body != nil {
			r.body.Close()
			r.body = nil
		}
		r.md5 = nil
		r.pos = np
	}
	return np, nil
}

func (r *reader) Close() error {
	if r.body != nil {
		err := r.body.Close()
		r.body = nil
		return err
	}
	return nil
}

func (r *reader) Entry() (fs.Entry, error) { return r.f, nil }

// ---------- in-memory file (sidecar) ----------

type memFile struct {
	name  string
	data  []byte
	mtime time.Time
}

func newMemFile(name string, data []byte) *memFile {
	// Derive a deterministic mtime from the content: identical sidecars are deduplicated
	// via kopia's metadata cache, changed sidecars are always re-read.
	h := sha256.Sum256(data)
	ns := int64(binary.BigEndian.Uint64(h[:8]) & (1<<61 - 1))
	return &memFile{name: name, data: data, mtime: time.Unix(0, ns).UTC()}
}

func (m *memFile) Name() string                { return m.name }
func (m *memFile) Size() int64                 { return int64(len(m.data)) }
func (m *memFile) Mode() os.FileMode           { return 0o644 }
func (m *memFile) ModTime() time.Time          { return m.mtime }
func (m *memFile) IsDir() bool                 { return false }
func (m *memFile) Sys() any                    { return nil }
func (m *memFile) Owner() fs.OwnerInfo         { return fs.OwnerInfo{} }
func (m *memFile) Device() fs.DeviceInfo       { return fs.DeviceInfo{} }
func (m *memFile) LocalFilesystemPath() string { return "" }
func (m *memFile) Close()                      {}

func (m *memFile) Open(context.Context) (fs.Reader, error) {
	return &memReader{m: m, r: strings.NewReader(string(m.data))}, nil
}

type memReader struct {
	m *memFile
	r *strings.Reader
}

func (r *memReader) Read(p []byte) (int, error)                { return r.r.Read(p) }
func (r *memReader) Seek(off int64, whence int) (int64, error) { return r.r.Seek(off, whence) }
func (r *memReader) Close() error                              { return nil }
func (r *memReader) Entry() (fs.Entry, error)                  { return r.m, nil }

var (
	_ fs.Directory = (*dir)(nil)
	_ fs.File      = (*file)(nil)
	_ fs.File      = (*memFile)(nil)
)
