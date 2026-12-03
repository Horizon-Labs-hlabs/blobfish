package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/upload"

	bfrepo "github.com/Horizon-Labs-hlabs/blobfish/internal/repo"
)

// ConfigSource is the kopia source under which blobfish stores copies of its own configuration
// database in every repository (encrypted by the repository; secrets inside remain sealed with
// the master key).
var ConfigSource = snapshot.SourceInfo{Host: bfrepo.Hostname, UserName: "blobfish-config", Path: "/blobfish/config"}

// SnapshotConfig snapshots a local directory (containing the exported config DB) as ConfigSource.
func SnapshotConfig(ctx context.Context, rep repo.Repository, dir string) (string, error) {
	root, err := localfs.Directory(dir)
	if err != nil {
		return "", err
	}
	var id string
	err = repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-config-backup"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		pol := &policy.Policy{RetentionPolicy: RetentionFrom(10, 0, 30, 0, 12, 0)}
		if err := policy.SetPolicy(ctx, w, ConfigSource, pol); err != nil {
			return err
		}
		tree, err := policy.TreeForSource(ctx, w, ConfigSource)
		if err != nil {
			return err
		}
		prev, err := snapshot.FindPreviousManifests(ctx, w, ConfigSource, nil)
		if err != nil {
			return err
		}
		u := upload.NewUploader(w)
		u.DisableIgnoreRules = true
		man, err := u.Upload(ctx, root, tree, ConfigSource, prev...)
		if err != nil {
			return err
		}
		if man.IncompleteReason != "" {
			return fmt.Errorf("config snapshot incomplete: %s", man.IncompleteReason)
		}
		man.Description = "blobfish configuration " + time.Now().UTC().Format(time.RFC3339)
		mid, err := snapshot.SaveSnapshot(ctx, w, man)
		if err != nil {
			return err
		}
		id = string(mid)
		_, err = policy.ApplyRetentionPolicy(ctx, w, ConfigSource, true)
		return err
	})
	return id, err
}
