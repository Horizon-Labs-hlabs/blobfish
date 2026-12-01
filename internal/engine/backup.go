// Package engine implements backup, restore, browse, verification and maintenance
// operations on top of kopia repositories and S3.
package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/compression"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/upload"

	bfrepo "github.com/blobfish/blobfish/internal/repo"
	"github.com/blobfish/blobfish/internal/s3fs"
)

// Logger receives run log lines.
type Logger func(level, msg string)

// Tag keys stored on snapshot manifests.
const (
	TagBucket   = "blobfish:bucket"
	TagPrefix   = "blobfish:prefix"
	TagEndpoint = "blobfish:endpoint"
	TagJob      = "blobfish:job"
	TagListedAt = "blobfish:listed-at"
	TagObjects  = "blobfish:objects"
	TagBytes    = "blobfish:bytes"
)

// SourceFor returns the kopia source identity of a job.
func SourceFor(jobID int64, bucket, prefix string) snapshot.SourceInfo {
	p := "s3://" + bucket
	if pr := strings.TrimSuffix(prefix, "/"); pr != "" {
		p += "/" + pr
	}
	return snapshot.SourceInfo{Host: bfrepo.Hostname, UserName: "job" + strconv.FormatInt(jobID, 10), Path: p}
}

// BackupParams describe a backup run.
type BackupParams struct {
	JobID       int64
	JobName     string
	Client      *s3.Client
	Compat      bool
	Endpoint    string
	Bucket      string
	Prefix      string
	Includes    []string
	Excludes    []string
	BackupTags  bool
	Parallelism int
	Compression string
	Retention   policy.RetentionPolicy
}

// BackupResult summarizes a backup.
type BackupResult struct {
	SnapshotID      string `json:"snapshotId"`
	Files           int64  `json:"files"`
	Dirs            int64  `json:"dirs"`
	TotalBytes      int64  `json:"totalBytes"`
	HashedFiles     int32  `json:"hashedFiles"`
	HashedBytes     int64  `json:"hashedBytes"`
	CachedFiles     int32  `json:"cachedFiles"`
	CachedBytes     int64  `json:"cachedBytes"`
	UploadedBytes   int64  `json:"uploadedBytes"`
	Errors          int    `json:"errors"`
	IgnoredErrors   int    `json:"ignoredErrors"`
	S3Lists         int64  `json:"s3Lists"`
	S3Heads         int64  `json:"s3Heads"`
	S3Gets          int64  `json:"s3Gets"`
	S3BytesRead     int64  `json:"s3BytesRead"`
	Excluded        int64  `json:"excluded"`
	ExpiredSnaps    int    `json:"expiredSnapshots"`
	Incomplete      string `json:"incomplete,omitempty"`
	DurationSeconds int64  `json:"durationSeconds"`
}

// Progress is the live state of a backup (read concurrently by the GUI).
type Progress struct {
	HashedBytes   atomic.Int64
	CachedBytes   atomic.Int64
	UploadedBytes atomic.Int64
	HashedFiles   atomic.Int64
	CachedFiles   atomic.Int64
	EstFiles      atomic.Int64
	EstBytes      atomic.Int64
	Errors        atomic.Int64
	mu            sync.Mutex
	currentDir    string
}

// CurrentDir returns the directory being processed.
func (p *Progress) CurrentDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.currentDir
}

type progress struct {
	upload.NullUploadProgress
	p   *Progress
	log Logger
}

func (u *progress) Enabled() bool                         { return true }
func (u *progress) HashedBytes(n int64)                   { u.p.HashedBytes.Add(n) }
func (u *progress) UploadedBytes(n int64)                 { u.p.UploadedBytes.Add(n) }
func (u *progress) CachedFile(_ string, n int64)          { u.p.CachedFiles.Add(1); u.p.CachedBytes.Add(n) }
func (u *progress) FinishedHashingFile(_ string, _ int64) { u.p.HashedFiles.Add(1) }
func (u *progress) EstimatedDataSize(files, bytes int64)  { u.p.EstFiles.Store(files); u.p.EstBytes.Store(bytes) }
func (u *progress) StartedDirectory(d string) {
	u.p.mu.Lock()
	u.p.currentDir = d
	u.p.mu.Unlock()
}

func (u *progress) Error(path string, err error, ignored bool) {
	u.p.Errors.Add(1)
	lvl := "error"
	if ignored {
		lvl = "warn"
	}
	u.log(lvl, fmt.Sprintf("%s: %v", path, err))
}

func (u *progress) EstimationParameters() upload.EstimationParameters {
	return upload.EstimationParameters{Type: upload.EstimationTypeClassic}
}

// Backup snapshots an S3 bucket/prefix into the repository.
func Backup(ctx context.Context, rep repo.Repository, p BackupParams, prog *Progress, log Logger) (*BackupResult, error) {
	start := time.Now()
	prefix := s3fs.NormalizePrefix(p.Prefix)
	si := SourceFor(p.JobID, p.Bucket, prefix)
	res := &BackupResult{}

	prev, err := snapshot.FindPreviousManifests(ctx, rep, si, nil)
	if err != nil {
		return nil, fmt.Errorf("find previous snapshots: %w", err)
	}
	var prevRoot fs.Directory
	if len(prev) > 0 {
		if e, err := snapshotfs.SnapshotRoot(rep, prev[0]); err == nil {
			prevRoot, _ = e.(fs.Directory)
		}
		log("info", fmt.Sprintf("incremental backup based on %d previous snapshot(s)", len(prev)))
	} else {
		log("info", "first backup of this source (full)")
	}

	stats := &s3fs.Stats{}
	listedAt := time.Now().UTC()
	root, err := s3fs.NewRoot(&s3fs.Options{
		Client: p.Client, Bucket: p.Bucket, Prefix: prefix, Includes: p.Includes, Excludes: p.Excludes,
		BackupTags: p.BackupTags, Compat: p.Compat, Stats: stats, Prev: prevRoot, Logf: log,
	})
	if err != nil {
		return nil, err
	}

	var man *snapshot.Manifest
	err = repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-backup"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		pol := sourcePolicy(p)
		if err := policy.SetPolicy(ctx, w, si, pol); err != nil {
			return fmt.Errorf("set policy: %w", err)
		}
		tree, err := policy.TreeForSource(ctx, w, si)
		if err != nil {
			return err
		}
		u := upload.NewUploader(w)
		u.Progress = &progress{p: prog, log: log}
		u.ParallelUploads = max(1, p.Parallelism)
		u.DisableIgnoreRules = true // S3 objects named .kopiaignore must not influence the backup
		u.FailFast = false
		go func() {
			<-ctx.Done()
			u.Cancel()
		}()
		man, err = u.Upload(ctx, root, tree, si, prev...)
		if err != nil {
			return err
		}
		if man.IncompleteReason == upload.IncompleteReasonCanceled || ctx.Err() != nil {
			return context.Canceled
		}
		man.Description = "blobfish job " + p.JobName
		man.Tags = map[string]string{TagBucket: p.Bucket, TagPrefix: prefix, TagEndpoint: p.Endpoint, TagJob: p.JobName, TagListedAt: listedAt.Format(time.RFC3339),
			TagObjects: strconv.FormatInt(stats.Objects.Load(), 10), TagBytes: strconv.FormatInt(stats.Bytes.Load(), 10)}
		id, err := snapshot.SaveSnapshot(ctx, w, man)
		if err != nil {
			return fmt.Errorf("save snapshot: %w", err)
		}
		res.SnapshotID = string(id)
		expired, err := policy.ApplyRetentionPolicy(ctx, w, si, true)
		if err != nil {
			return fmt.Errorf("retention: %w", err)
		}
		res.ExpiredSnaps = len(expired)
		return nil
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return nil, context.Canceled
		}
		return nil, err
	}

	if man.RootEntry != nil && man.RootEntry.DirSummary != nil {
		ds := man.RootEntry.DirSummary
		res.Errors, res.IgnoredErrors = ds.FatalErrorCount, ds.IgnoredErrorCount
	}
	// counts exclude blobfish's per-directory metadata files
	res.Files, res.Dirs, res.TotalBytes = stats.Objects.Load(), stats.Dirs.Load(), stats.Bytes.Load()
	res.HashedFiles, res.HashedBytes = man.Stats.NonCachedFiles, prog.HashedBytes.Load()
	res.CachedFiles, res.CachedBytes = man.Stats.CachedFiles, prog.CachedBytes.Load()
	res.UploadedBytes = prog.UploadedBytes.Load()
	res.S3Lists, res.S3Heads, res.S3Gets, res.S3BytesRead = stats.Lists.Load(), stats.Heads.Load(), stats.Gets.Load(), stats.BytesRead.Load()
	res.Excluded = stats.Excluded.Load()
	res.Incomplete = man.IncompleteReason
	res.DurationSeconds = int64(time.Since(start).Seconds())
	log("info", fmt.Sprintf("snapshot %s saved: %d files, %s total, %s read from S3, %s new data written to repository, %d snapshot(s) expired by retention",
		res.SnapshotID, res.Files, HumanBytes(res.TotalBytes), HumanBytes(res.S3BytesRead), HumanBytes(res.UploadedBytes), res.ExpiredSnaps))
	return res, nil
}

func sourcePolicy(p BackupParams) *policy.Policy {
	pol := &policy.Policy{RetentionPolicy: p.Retention}
	if p.Compression != "" {
		name := compression.Name(p.Compression)
		if p.Compression == "none" {
			name = "none"
		}
		pol.CompressionPolicy.CompressorName = name
	}
	// Never interpret objects of the bucket as kopia control files (.kopiaignore, CACHEDIR.TAG):
	// "%none" can never be an encoded entry name.
	f := policy.OptionalBool(false)
	pol.FilesPolicy = policy.FilesPolicy{DotIgnoreFiles: []string{"%none"}, NoParentDotIgnoreFiles: true, NoParentIgnoreRules: true, IgnoreCacheDirectories: &f}
	par := policy.OptionalInt(max(1, p.Parallelism))
	pol.UploadPolicy.MaxParallelFileReads = &par
	return pol
}

// RetentionFrom converts keep counts into a kopia retention policy (0 = not used).
func RetentionFrom(latest, hourly, daily, weekly, monthly, annual int) policy.RetentionPolicy {
	opt := func(n int) *policy.OptionalInt {
		v := policy.OptionalInt(max(0, n))
		return &v
	}
	t := policy.OptionalBool(false)
	return policy.RetentionPolicy{
		KeepLatest: opt(latest), KeepHourly: opt(hourly), KeepDaily: opt(daily),
		KeepWeekly: opt(weekly), KeepMonthly: opt(monthly), KeepAnnual: opt(annual),
		IgnoreIdenticalSnapshots: &t,
	}
}

// ApplyRetention stores the job's current retention policy for a source and expires
// snapshots accordingly (without running a backup). Returns the number of removed snapshots.
func ApplyRetention(ctx context.Context, rep repo.Repository, si snapshot.SourceInfo, rp policy.RetentionPolicy, dryRun bool) (int, error) {
	if dryRun {
		// evaluate the new rules without writing anything
		snaps, err := snapshot.ListSnapshots(ctx, rep, si)
		if err != nil {
			return 0, err
		}
		rp.ComputeRetentionReasons(snaps)
		n := 0
		for _, m := range snaps {
			if len(m.RetentionReasons) == 0 && len(m.Pins) == 0 {
				n++
			}
		}
		return n, nil
	}
	var n int
	err := repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-retention"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		pol, err := policy.GetDefinedPolicy(ctx, w, si)
		if err != nil || pol == nil {
			pol = &policy.Policy{}
		}
		pol.RetentionPolicy = rp
		if err := policy.SetPolicy(ctx, w, si, pol); err != nil {
			return err
		}
		ids, err := policy.ApplyRetentionPolicy(ctx, w, si, true)
		n = len(ids)
		return err
	})
	return n, err
}

// HumanBytes formats a byte count.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ParsePatterns splits newline/comma separated glob patterns.
func ParsePatterns(s string) []string {
	var out []string
	for _, l := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}
