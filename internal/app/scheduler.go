package app

import (
	"context"
	"errors"
	"time"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/cron"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

// NextRun computes the next activation of a cron expression after t (nil if none/empty).
func NextRun(expr string, t time.Time) (*time.Time, error) {
	if expr == "" {
		return nil, nil
	}
	s, err := cron.Parse(expr)
	if err != nil {
		return nil, err
	}
	n := s.Next(t)
	if n.IsZero() {
		return nil, nil
	}
	return &n, nil
}

// Scheduler triggers due backups, verifications and maintenance until ctx ends.
// Missed runs (e.g. while the container was down) are caught up exactly once.
func (a *App) Scheduler(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		if !a.Locked() {
			a.tick(ctx, time.Now())
			a.watch(ctx, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) tick(ctx context.Context, now time.Time) {
	jobs, err := a.Store.ListJobs(ctx)
	if err != nil {
		a.Log.Error("scheduler: list jobs", "err", err)
		return
	}
	for _, j := range jobs {
		if !j.Enabled || j.Schedule == "" {
			continue
		}
		if j.NextRun == nil {
			n, err := NextRun(j.Schedule, now)
			if err == nil {
				_ = a.Store.SetJobNextRun(ctx, j.ID, n)
			}
			continue
		}
		if j.NextRun.After(now) {
			continue
		}
		jid, rid := j.ID, j.RepositoryID
		err := a.Runner.Enqueue(ctx, &store.Run{Kind: store.KindBackup, JobID: &jid, RepositoryID: &rid, Title: "Backup " + j.Name, Trigger: "zeitplan"}, nil)
		if err != nil && !errors.Is(err, ErrAlreadyActive) {
			a.Log.Error("scheduler: enqueue backup", "job", j.Name, "err", err)
		}
		n, _ := NextRun(j.Schedule, now)
		_ = a.Store.SetJobNextRun(ctx, j.ID, n)
	}

	repos, err := a.Store.ListRepositories(ctx)
	if err != nil {
		return
	}
	for _, r := range repos {
		if !r.Initialized {
			continue
		}
		changed := false
		nv, nm := r.NextVerify, r.NextMaintenance
		if r.VerifySchedule != "" {
			if nv == nil {
				nv, _ = NextRun(r.VerifySchedule, now)
				changed = true
			} else if !nv.After(now) {
				rid := r.ID
				_ = a.Runner.Enqueue(ctx, &store.Run{Kind: store.KindVerify, RepositoryID: &rid, Title: "Verifikation " + r.Name, Trigger: "zeitplan"},
					map[string]any{"percent": r.VerifyPercent})
				nv, _ = NextRun(r.VerifySchedule, now)
				changed = true
			}
		}
		if r.MaintenanceSchedule != "" {
			if nm == nil {
				nm, _ = NextRun(r.MaintenanceSchedule, now)
				changed = true
			} else if !nm.After(now) {
				rid := r.ID
				_ = a.Runner.Enqueue(ctx, &store.Run{Kind: store.KindMaintenance, RepositoryID: &rid, Title: "Maintenance " + r.Name, Trigger: "zeitplan"},
					map[string]any{"mode": "auto"})
				nm, _ = NextRun(r.MaintenanceSchedule, now)
				changed = true
			}
		}
		if changed {
			_ = a.Store.SetRepoNext(ctx, r.ID, nv, nm)
		}
	}
}
