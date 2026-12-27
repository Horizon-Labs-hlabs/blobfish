package engine

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"
)

// VerifyResult summarizes a verification.
type VerifyResult struct {
	Snapshots       int      `json:"snapshots"`
	Percent         float64  `json:"percent"`
	ProcessedObjs   int64    `json:"processedObjects"`
	ReadFiles       int64    `json:"readFiles"`
	ReadBytes       int64    `json:"readBytes"`
	Errors          int      `json:"errors"`
	ErrorSamples    []string `json:"errorSamples,omitempty"`
	DurationSeconds int64    `json:"durationSeconds"`
}

// Verify checks that every snapshot's directory structure and all referenced contents
// exist in the repository, and fully reads (decrypts + authenticates) the given
// percentage of file contents.
func Verify(ctx context.Context, rep repo.Repository, percent float64, log Logger) (*VerifyResult, error) {
	start := time.Now()
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		return nil, errors.New("verify requires a direct repository connection")
	}
	blobMap := map[blob.ID]blob.Metadata{}
	if err := dr.BlobReader().ListBlobs(ctx, "", func(bm blob.Metadata) error {
		blobMap[bm.BlobID] = bm
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list blobs: %w", err)
	}
	log("info", fmt.Sprintf("repository contains %d blobs", len(blobMap)))

	v := snapshotfs.NewVerifier(ctx, rep, snapshotfs.VerifierOptions{VerifyFilesPercent: percent, BlobMap: blobMap, MaxErrors: 0, Parallelism: 8})
	res := &VerifyResult{Percent: percent}
	vr, err := v.InParallel(ctx, func(tw *snapshotfs.TreeWalker) error {
		srcs, err := snapshot.ListSources(ctx, rep)
		if err != nil {
			return err
		}
		for _, s := range srcs {
			mans, err := snapshot.ListSnapshots(ctx, rep, s)
			if err != nil {
				return err
			}
			for _, m := range mans {
				root, err := snapshotfs.SnapshotRoot(rep, m)
				if err != nil {
					return err
				}
				res.Snapshots++
				if err := tw.Process(ctx, root, s.String()+"@"+m.StartTime.ToTime().Format(time.RFC3339)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	res.ProcessedObjs = vr.Stats.ProcessedObjectCount
	res.ReadFiles = vr.Stats.ReadFileCount
	res.ReadBytes = vr.Stats.ReadBytes
	res.Errors = vr.ErrorCount
	for i, e := range vr.ErrorStrings {
		if i >= 50 {
			break
		}
		res.ErrorSamples = append(res.ErrorSamples, e)
		log("error", e)
	}
	res.DurationSeconds = int64(time.Since(start).Seconds())
	if err != nil && res.Errors == 0 {
		return res, err
	}
	log("info", fmt.Sprintf("verified %d snapshot(s): %d objects checked, %d files (%s) fully read, %d error(s)",
		res.Snapshots, res.ProcessedObjs, res.ReadFiles, HumanBytes(res.ReadBytes), res.Errors))
	return res, nil
}

// Maintenance runs kopia maintenance. mode: "auto", "quick" or "full". Full maintenance
// performs snapshot garbage collection and frees space of expired snapshots, using the
// full safety margins (data referenced by in-flight snapshots is never deleted).
func Maintenance(ctx context.Context, rep repo.Repository, mode string, log Logger) error {
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		return errors.New("maintenance requires a direct repository connection")
	}
	m := maintenance.ModeAuto
	switch mode {
	case "quick":
		m = maintenance.ModeQuick
	case "full":
		m = maintenance.ModeFull
	}
	log("info", "starting "+string(m)+" maintenance")
	return repo.DirectWriteSession(ctx, dr, repo.WriteSessionOptions{Purpose: "blobfish-maintenance"}, func(ctx context.Context, dw repo.DirectRepositoryWriter) error {
		return snapshotmaintenance.Run(ctx, dw, m, mode != "auto", maintenance.SafetyFull)
	})
}

// RepoStats are storage statistics.
type RepoStats struct {
	PhysicalBytes   int64     `json:"physicalBytes"`
	Blobs           int64     `json:"blobs"`
	Snapshots       int       `json:"snapshots"`
	Sources         int       `json:"sources"`
	LatestLogical   int64     `json:"latestLogicalBytes"` // sum of the latest snapshot of each source
	AllLogical      int64     `json:"allLogicalBytes"`    // sum over all retained snapshots
	FreeBytes       int64     `json:"freeBytes"`          // free space on the repository filesystem
	TotalBytes      int64     `json:"totalBytes"`
	ComputedAt      time.Time `json:"computedAt"`
	FormatHash      string    `json:"hash"`
	FormatEncrypt   string    `json:"encryption"`
	FormatECC       string    `json:"ecc"`
	FormatSplitter  string    `json:"splitter"`
	FormatVersion   int       `json:"formatVersion"`
	MaintenanceInfo string    `json:"maintenance,omitempty"`
	// Cleanup state: pack files no index refers to (left by cancelled or still running
	// backups) and data of expired snapshots that garbage collection already released.
	OrphanBytes      int64     `json:"orphanBytes"`
	OrphanBlobs      int64     `json:"orphanBlobs"`
	ReleasedBytes    int64     `json:"releasedBytes"`
	LastFullGC       time.Time `json:"lastFullGC"`
	LastBlobCleanup  time.Time `json:"lastBlobCleanup"`
	LastConfigBackup time.Time `json:"lastConfigBackup"`
}

// UsedBytes returns the used space of the repository filesystem.
func (s RepoStats) UsedBytes() int64 { return s.TotalBytes - s.FreeBytes }

// DedupRatio returns logical/physical for all retained snapshots.
func (s RepoStats) DedupRatio() float64 {
	if s.PhysicalBytes == 0 {
		return 0
	}
	return float64(s.AllLogical) / float64(s.PhysicalBytes)
}

// Stats computes repository statistics.
func Stats(ctx context.Context, rep repo.Repository, path string) (*RepoStats, error) {
	st := &RepoStats{ComputedAt: time.Now()}
	dr, ok := rep.(repo.DirectRepository)
	if ok {
		// Pack files referenced by the index (including contents already marked deleted).
		referenced := map[blob.ID]struct{}{}
		if err := dr.ContentReader().IterateContents(ctx, content.IterateOptions{IncludeDeleted: true}, func(ci content.Info) error {
			referenced[ci.PackBlobID] = struct{}{}
			if ci.Deleted {
				st.ReleasedBytes += int64(ci.PackedLength)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if err := dr.BlobReader().ListBlobs(ctx, "", func(bm blob.Metadata) error {
			st.PhysicalBytes += bm.Length
			st.Blobs++
			if isPackBlob(bm.BlobID) {
				if _, ok := referenced[bm.BlobID]; !ok {
					st.OrphanBytes += bm.Length
					st.OrphanBlobs++
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		cf := dr.ContentReader().ContentFormat()
		st.FormatHash, st.FormatEncrypt = cf.GetHashFunction(), cf.GetEncryptionAlgorithm()
		st.FormatVersion = int(cf.GetCachedMutableParameters().Version)
		st.FormatECC = cf.GetECCAlgorithm()
		of := dr.ObjectFormat()
		st.FormatSplitter = of.Splitter
		if s, err := maintenance.GetSchedule(ctx, dr); err == nil && s != nil {
			st.LastFullGC = lastSuccess(s.Runs[maintenance.TaskSnapshotGarbageCollection])
			st.LastBlobCleanup = lastSuccess(s.Runs[maintenance.TaskDeleteOrphanedBlobsFull])
			if !s.NextFullMaintenanceTime.IsZero() {
				st.MaintenanceInfo = "nächste Full-Maintenance frühestens " + s.NextFullMaintenanceTime.Local().Format("02.01.2006 15:04")
			}
		}
	}
	srcs, err := snapshot.ListSources(ctx, rep)
	if err != nil {
		return nil, err
	}
	for _, s := range srcs {
		mans, err := snapshot.ListSnapshots(ctx, rep, s)
		if err != nil {
			return nil, err
		}
		if s == ConfigSource {
			for _, m := range mans {
				if t := m.StartTime.ToTime(); t.After(st.LastConfigBackup) {
					st.LastConfigBackup = t
				}
			}
			continue
		}
		st.Sources++
		var latest *snapshot.Manifest
		for _, m := range mans {
			st.Snapshots++
			if m.RootEntry != nil && m.RootEntry.DirSummary != nil {
				st.AllLogical += m.RootEntry.DirSummary.TotalFileSize
			}
			if latest == nil || m.StartTime.After(latest.StartTime) {
				latest = m
			}
		}
		if latest != nil && latest.RootEntry != nil && latest.RootEntry.DirSummary != nil {
			st.LatestLogical += latest.RootEntry.DirSummary.TotalFileSize
		}
	}
	var sfs syscall.Statfs_t
	if err := syscall.Statfs(path, &sfs); err == nil {
		st.FreeBytes = int64(sfs.Bavail) * int64(sfs.Bsize)  //nolint:gosec // file system sizes fit into int64
		st.TotalBytes = int64(sfs.Blocks) * int64(sfs.Bsize) //nolint:gosec // file system sizes fit into int64
	}
	return st, nil
}

// isPackBlob reports whether a blob is a kopia pack file (data or metadata contents).
func isPackBlob(id blob.ID) bool {
	return len(id) > 0 && (id[0] == byte(content.PackBlobIDPrefixRegular[0]) || id[0] == byte(content.PackBlobIDPrefixSpecial[0]))
}

func lastSuccess(runs []maintenance.RunInfo) time.Time {
	var t time.Time
	for _, r := range runs {
		if r.Success && r.End.After(t) {
			t = r.End
		}
	}
	return t
}
