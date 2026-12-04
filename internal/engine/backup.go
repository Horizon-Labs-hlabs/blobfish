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

	bfrepo "github.com/Horizon-Labs-hlabs/blobfish/internal/repo"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3fs"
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
	// TagShrink marks a snapshot whose source shrank suspiciously ("suspect") until the
	// operator confirms the new size ("accepted"). Retention is suspended meanwhile.
	TagShrink = "blobfish:shrink-guard"
)

// Shrink guard states.
const (
	ShrinkSuspect  = "suspect"
	ShrinkAccepted = "accepted"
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
	// ShrinkGuardPct suspends retention when the number of objects drops by more than this
	// percentage compared to the last trusted snapshot (0 = off; an empty source always triggers).
	ShrinkGuardPct int
	// ProtectDays: snapshots younger than this are never removed by retention.
	ProtectDays int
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
	ProtectedSnaps  int    `json:"protectedSnapshots"`
	Stored          int64  `json:"stored"`      // objects actually stored in the snapshot
	Missing         int64  `json:"missing"`     // listed but not stored (unreadable)
	MetaErrors      int64  `json:"metaErrors"`  // stored, but S3 metadata (HEAD/tags) unreadable
	Changed         int64  `json:"changed"`     // replaced between listing and reading (not stored)
	Resumed         int64  `json:"resumed"`     // interrupted transfers resumed
	PrevObjects     int64  `json:"prevObjects"` // objects in the last trusted snapshot
	ShrinkGuard     bool   `json:"shrinkGuard"` // retention suspended because the source shrank
	ShrinkReason    string `json:"shrinkReason,omitempty"`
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
func (u *progress) EstimatedDataSize(files, bytes int64) {
	u.p.EstFiles.Store(files)
	u.p.EstBytes.Store(bytes)
}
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
	allSnaps, err := snapshot.ListSnapshots(ctx, rep, si)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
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
	err = repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-backup", OnUpload: func(n int64) { prog.UploadedBytes.Add(n) }}, func(ctx context.Context, w repo.RepositoryWriter) error {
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

		// Completeness: every listed object must be in the snapshot. Each listed directory
		// (including the root) carries exactly one metadata sidecar file.
		if ds := man.RootEntry.DirSummary; ds != nil {
			res.Stored = ds.TotalFileCount - (stats.Dirs.Load() + 1)
		}
		res.Missing = max(0, stats.Objects.Load()-res.Stored)

		// Shrink guard against misconfigured/faulty sources (empty or truncated listings).
		res.PrevObjects = lastTrustedObjects(allSnaps)
		if reason := shrinkCheck(res.PrevObjects, res.Stored, p.ShrinkGuardPct); reason != "" {
			res.ShrinkGuard, res.ShrinkReason = true, reason
			man.Tags[TagShrink] = ShrinkSuspect
		}

		id, err := snapshot.SaveSnapshot(ctx, w, man)
		if err != nil {
			return fmt.Errorf("save snapshot: %w", err)
		}
		res.SnapshotID = string(id)
		if res.ShrinkGuard || suspectPending(allSnaps) {
			log("warn", "retention suspended: "+firstNonEmpty(res.ShrinkReason, "an earlier snapshot is still flagged by the shrink guard")+
				" – confirm the new size on the job page once the source is verified")
			return nil
		}
		rp := p.Retention
		deleted, protected, err := expire(ctx, w, si, &rp, protectBefore(p.ProtectDays), false)
		if err != nil {
			return fmt.Errorf("retention: %w", err)
		}
		res.ExpiredSnaps, res.ProtectedSnaps = deleted, protected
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
	res.Changed, res.Resumed = stats.Changed.Load(), stats.Resumed.Load()
	if res.Missing > 0 {
		detail := ""
		if res.Changed > 0 {
			detail = fmt.Sprintf("; %d of them were changed in the bucket while the backup ran and are backed up by the next run", res.Changed)
		}
		log("error", fmt.Sprintf("snapshot incomplete: %d of %d listed objects could not be stored (see errors above)%s", res.Missing, res.Files, detail))
	}
	if res.Resumed > 0 {
		log("info", fmt.Sprintf("%d interrupted S3 transfer(s) were resumed", res.Resumed))
	}
	res.HashedFiles, res.HashedBytes = man.Stats.NonCachedFiles, prog.HashedBytes.Load()
	res.CachedFiles, res.CachedBytes = man.Stats.CachedFiles, prog.CachedBytes.Load()
	res.UploadedBytes = prog.UploadedBytes.Load()
	res.S3Lists, res.S3Heads, res.S3Gets, res.S3BytesRead = stats.Lists.Load(), stats.Heads.Load(), stats.Gets.Load(), stats.BytesRead.Load()
	res.Excluded = stats.Excluded.Load()
	if res.MetaErrors = stats.MetaErrors.Load(); res.MetaErrors > 0 {
		log("warn", fmt.Sprintf("metadata (Content-Type, user metadata, tags) of %d object(s) could not be read; the data is backed up, the next run fetches the metadata again", res.MetaErrors))
	}
	res.Incomplete = man.IncompleteReason
	res.DurationSeconds = int64(time.Since(start).Seconds())
	log("info", fmt.Sprintf("snapshot %s saved: %d files, %s total, %s read from S3, %s new data written to repository, %d snapshot(s) expired by retention",
		res.SnapshotID, res.Files, HumanBytes(res.TotalBytes), HumanBytes(res.S3BytesRead), HumanBytes(res.UploadedBytes), res.ExpiredSnaps))
	return res, nil
}

func sourcePolicy(p BackupParams) *policy.Policy {
	pol := &policy.Policy{RetentionPolicy: KeepAll()}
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

// KeepAll is the retention policy stored in the repository for blobfish sources.
//
// kopia applies the stored policy on its own while writing mid-upload checkpoints of
// long backups (every 45 min), which would delete snapshots past blobfish's
// protection period and shrink guard. Only blobfish itself expires snapshots – with
// the job's rules from its database, see expire – so the repository policy keeps
// everything.
func KeepAll() policy.RetentionPolicy {
	return RetentionFrom(1<<30, 0, 0, 0, 0, 0)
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

// ErrShrinkPending is returned when retention is requested while the shrink guard flagged a snapshot.
var ErrShrinkPending = errors.New("Aufbewahrung ausgesetzt: der Schrumpf-Schutz hat einen Snapshot markiert – erst die neue Größe bestätigen")

// ApplyRetention stores the job's current retention policy for a source and expires
// snapshots accordingly (without running a backup). Snapshots younger than protectDays
// are never removed. Returns removed and protected counts.
func ApplyRetention(ctx context.Context, rep repo.Repository, si snapshot.SourceInfo, rp policy.RetentionPolicy, protectDays int, dryRun bool) (deleted, protected int, err error) {
	snaps, err := snapshot.ListSnapshots(ctx, rep, si)
	if err != nil {
		return 0, 0, err
	}
	if suspectPending(snaps) {
		return 0, 0, ErrShrinkPending
	}
	if dryRun {
		return countExpired(snaps, rp, protectBefore(protectDays))
	}
	err = repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-retention"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		pol, err := policy.GetDefinedPolicy(ctx, w, si)
		if err != nil || pol == nil {
			pol = &policy.Policy{}
		}
		pol.RetentionPolicy = KeepAll()
		if err := policy.SetPolicy(ctx, w, si, pol); err != nil {
			return err
		}
		deleted, protected, err = expire(ctx, w, si, &rp, protectBefore(protectDays), false)
		return err
	})
	return deleted, protected, err
}

// AcceptShrink marks flagged snapshots of a source as accepted (operator confirmed the new size).
func AcceptShrink(ctx context.Context, rep repo.Repository, si snapshot.SourceInfo) (int, error) {
	n := 0
	err := repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-shrink-accept"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		snaps, err := snapshot.ListSnapshots(ctx, w, si)
		if err != nil {
			return err
		}
		for _, m := range snaps {
			if m.Tags[TagShrink] == ShrinkSuspect {
				m.Tags[TagShrink] = ShrinkAccepted
				if err := snapshot.UpdateSnapshot(ctx, w, m); err != nil {
					return err
				}
				n++
			}
		}
		return nil
	})
	return n, err
}

// ShrinkPending reports whether a source has a snapshot flagged by the shrink guard.
func ShrinkPending(ctx context.Context, rep repo.Repository, si snapshot.SourceInfo) (bool, error) {
	snaps, err := snapshot.ListSnapshots(ctx, rep, si)
	if err != nil {
		return false, err
	}
	return suspectPending(snaps), nil
}

func suspectPending(snaps []*snapshot.Manifest) bool {
	for _, m := range snaps {
		if m.Tags[TagShrink] == ShrinkSuspect {
			return true
		}
	}
	return false
}

// lastTrustedObjects returns the object count of the newest snapshot not flagged as suspect.
func lastTrustedObjects(snaps []*snapshot.Manifest) int64 {
	var best *snapshot.Manifest
	for _, m := range snaps {
		if m.Tags[TagShrink] == ShrinkSuspect || m.Tags[TagObjects] == "" {
			continue
		}
		if best == nil || m.StartTime.After(best.StartTime) {
			best = m
		}
	}
	if best == nil {
		return -1 // no reference yet (first backup)
	}
	n, _ := strconv.ParseInt(best.Tags[TagObjects], 10, 64)
	return n
}

// shrinkCheck returns a reason when the new object count is implausible compared to the reference.
func shrinkCheck(prev, cur int64, pct int) string {
	if prev <= 0 {
		return ""
	}
	if cur == 0 {
		return fmt.Sprintf("source is empty (previous snapshot: %d objects) – wrong prefix, missing permissions or deleted data?", prev)
	}
	if pct > 0 && cur*100 < prev*int64(100-pct) {
		return fmt.Sprintf("object count dropped from %d to %d (more than %d%%)", prev, cur, pct)
	}
	return ""
}

func protectBefore(days int) time.Time {
	return time.Now().AddDate(0, 0, -max(0, days))
}

func countExpired(snaps []*snapshot.Manifest, rp policy.RetentionPolicy, before time.Time) (deleted, protected int, err error) {
	rp.ComputeRetentionReasons(snaps)
	latestComplete := latestCompleteStart(snaps)
	for _, m := range snaps {
		if len(m.RetentionReasons) > 0 || len(m.Pins) > 0 {
			continue
		}
		if !supersededCheckpoint(m, latestComplete) && m.StartTime.ToTime().After(before) {
			protected++
		} else {
			deleted++
		}
	}
	return deleted, protected, nil
}

// expire removes snapshots that no retention rule keeps, except those younger than `before`
// (deletion protection). rp overrides the stored policy when non-nil.
func expire(ctx context.Context, w repo.RepositoryWriter, si snapshot.SourceInfo, rp *policy.RetentionPolicy, before time.Time, dry bool) (deleted, protected int, err error) {
	snaps, err := snapshot.ListSnapshots(ctx, w, si)
	if err != nil {
		return 0, 0, err
	}
	if rp == nil {
		pol, _, _, err := policy.GetEffectivePolicy(ctx, w, si)
		if err != nil {
			return 0, 0, err
		}
		rp = &pol.RetentionPolicy
	}
	rp.ComputeRetentionReasons(snaps)
	latestComplete := latestCompleteStart(snaps)
	for _, m := range snaps {
		if len(m.RetentionReasons) > 0 || len(m.Pins) > 0 {
			continue
		}
		if !supersededCheckpoint(m, latestComplete) && m.StartTime.ToTime().After(before) {
			protected++
			continue
		}
		if !dry {
			if err := w.DeleteManifest(ctx, m.ID); err != nil {
				return deleted, protected, err
			}
		}
		deleted++
	}
	return deleted, protected, nil
}

// supersededCheckpoint reports a checkpoint of an interrupted run for which a newer
// complete snapshot exists. Checkpoints are no backups of their own, so they are
// removed right away instead of being kept for the protection period.
func supersededCheckpoint(m *snapshot.Manifest, latestComplete time.Time) bool {
	return m.IncompleteReason != "" && m.StartTime.ToTime().Before(latestComplete)
}

// latestCompleteStart returns the start time of the newest complete snapshot (zero if none).
func latestCompleteStart(snaps []*snapshot.Manifest) time.Time {
	var t time.Time
	for _, m := range snaps {
		if m.IncompleteReason == "" && m.StartTime.ToTime().After(t) {
			t = m.StartTime.ToTime()
		}
	}
	return t
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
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
