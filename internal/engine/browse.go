package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3fs"
)

// SnapshotInfo is a snapshot summary for the GUI.
type SnapshotInfo struct {
	ID         string
	Source     snapshot.SourceInfo
	Bucket     string
	Prefix     string
	Job        string
	Endpoint   string
	Start      time.Time
	End        time.Time
	Files      int64
	Bytes      int64
	Errors     int
	Incomplete string
	Retention  []string
	Pins       []string
}

// SourceSummary groups snapshots of one source.
type SourceSummary struct {
	Source    snapshot.SourceInfo
	Bucket    string
	Prefix    string
	Job       string
	Count     int
	Latest    time.Time
	LatestID  string
	LatestSum int64
}

func toInfo(m *snapshot.Manifest) SnapshotInfo {
	si := SnapshotInfo{ID: string(m.ID), Source: m.Source, Start: m.StartTime.ToTime(), End: m.EndTime.ToTime(), Incomplete: m.IncompleteReason, Retention: m.RetentionReasons, Pins: m.Pins}
	if m.Tags != nil {
		si.Bucket, si.Prefix, si.Job, si.Endpoint = m.Tags[TagBucket], m.Tags[TagPrefix], m.Tags[TagJob], m.Tags[TagEndpoint]
	}
	if si.Bucket == "" { // fall back to path "s3://bucket/prefix"
		p := strings.TrimPrefix(m.Source.Path, "s3://")
		si.Bucket, si.Prefix, _ = strings.Cut(p, "/")
	}
	if m.RootEntry != nil && m.RootEntry.DirSummary != nil {
		si.Files, si.Bytes, si.Errors = m.RootEntry.DirSummary.TotalFileCount, m.RootEntry.DirSummary.TotalFileSize, m.RootEntry.DirSummary.IgnoredErrorCount+m.RootEntry.DirSummary.FatalErrorCount
	}
	if n, err := strconv.ParseInt(m.Tags[TagObjects], 10, 64); err == nil {
		si.Files = n
	}
	if n, err := strconv.ParseInt(m.Tags[TagBytes], 10, 64); err == nil {
		si.Bytes = n
	}
	return si
}

// ListSources lists all snapshot sources in the repository.
func ListSources(ctx context.Context, rep repo.Repository) ([]SourceSummary, error) {
	srcs, err := snapshot.ListSources(ctx, rep)
	if err != nil {
		return nil, err
	}
	var out []SourceSummary
	for _, s := range srcs {
		if s == ConfigSource {
			continue // blobfish's own configuration backup, not an S3 source
		}
		snaps, err := snapshot.ListSnapshots(ctx, rep, s)
		if err != nil {
			return nil, err
		}
		if len(snaps) == 0 {
			continue
		}
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].StartTime.After(snaps[j].StartTime) })
		inf := toInfo(snaps[0])
		out = append(out, SourceSummary{Source: s, Bucket: inf.Bucket, Prefix: inf.Prefix, Job: inf.Job, Count: len(snaps), Latest: inf.Start, LatestID: inf.ID, LatestSum: inf.Bytes})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source.String() < out[j].Source.String() })
	return out, nil
}

// ListSnapshots lists snapshots of a source, newest first, with the retention reasons
// of the job's rules (rp; nil if the job no longer exists).
func ListSnapshots(ctx context.Context, rep repo.Repository, si snapshot.SourceInfo, rp *policy.RetentionPolicy) ([]SnapshotInfo, error) {
	snaps, err := snapshot.ListSnapshots(ctx, rep, si)
	if err != nil {
		return nil, err
	}
	if rp != nil {
		rp.ComputeRetentionReasons(snaps)
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].StartTime.After(snaps[j].StartTime) })
	out := make([]SnapshotInfo, 0, len(snaps))
	for _, m := range snaps {
		out = append(out, toInfo(m))
	}
	return out, nil
}

// LoadSnapshot loads one snapshot manifest.
func LoadSnapshot(ctx context.Context, rep repo.Repository, id string) (*snapshot.Manifest, error) {
	m, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(id))
	if err != nil {
		return nil, fmt.Errorf("snapshot %q: %w", id, err)
	}
	return m, nil
}

// SnapshotInfoOf returns the info of a manifest.
func SnapshotInfoOf(m *snapshot.Manifest) SnapshotInfo { return toInfo(m) }

// Resolve navigates to an encoded path inside a snapshot.
func Resolve(ctx context.Context, rep repo.Repository, m *snapshot.Manifest, encPath string) (fs.Entry, []string, error) {
	segs, err := s3fs.SplitPath(encPath)
	if err != nil {
		return nil, nil, err
	}
	root, err := snapshotfs.SnapshotRoot(rep, m)
	if err != nil {
		return nil, nil, err
	}
	cur := root
	for _, s := range segs {
		d, ok := cur.(fs.Directory)
		if !ok {
			return nil, nil, errors.New("path component is not a directory")
		}
		cur, err = d.Child(ctx, s)
		if err != nil {
			return nil, nil, fmt.Errorf("%q: %w", s, err)
		}
	}
	return cur, segs, nil
}

// BrowseEntry is one entry in a directory listing.
type BrowseEntry struct {
	Name        string // decoded (display)
	EncName     string // encoded (stable identifier)
	IsDir       bool
	Size        int64
	ModTime     time.Time
	ContentType string
	Key         string
	Files       int64
}

// Browse lists a directory of a snapshot.
func Browse(ctx context.Context, rep repo.Repository, m *snapshot.Manifest, encPath string) ([]BrowseEntry, *s3fs.Sidecar, error) {
	e, _, err := Resolve(ctx, rep, m, encPath)
	if err != nil {
		return nil, nil, err
	}
	d, ok := e.(fs.Directory)
	if !ok {
		return nil, nil, errors.New("not a directory")
	}
	sc, err := s3fs.ReadSidecar(ctx, d)
	if err != nil {
		return nil, nil, err
	}
	var out []BrowseEntry
	err = fs.IterateEntries(ctx, d, func(_ context.Context, c fs.Entry) error {
		if c.Name() == s3fs.SidecarName {
			return nil
		}
		name, derr := s3fs.DecodeSegment(c.Name())
		if derr != nil {
			name = c.Name()
		}
		be := BrowseEntry{Name: name, EncName: c.Name(), IsDir: c.IsDir(), Size: c.Size(), ModTime: c.ModTime()}
		if be.IsDir {
			if ds, ok := c.(fs.DirectoryWithSummary); ok {
				if s, err := ds.Summary(ctx); err == nil && s != nil {
					be.Size, be.Files = s.TotalFileSize, s.TotalFileCount
				}
			}
		} else if sc != nil {
			if om := sc.Objects[c.Name()]; om != nil {
				be.ContentType, be.Key = om.ContentType, om.Key
			}
		}
		if be.Name == "" {
			be.Name = "(leer)"
		}
		out = append(out, be)
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	return out, sc, err
}
