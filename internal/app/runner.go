package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/engine"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3x"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

// Runner executes runs with bounded concurrency.
type Runner struct {
	a   *App
	sem chan struct{}

	mu     sync.Mutex
	active map[int64]*ActiveRun
	wg     sync.WaitGroup
}

// ActiveRun is the in-memory state of a queued or running run.
type ActiveRun struct {
	ID       int64
	Kind     string
	JobID    int64
	RepoID   int64
	cancel   context.CancelFunc
	Backup   *engine.Progress
	Restore  *engine.RestoreProgress
	Started  time.Time
	Canceled bool
}

func newRunner(a *App, n int) *Runner {
	return &Runner{a: a, sem: make(chan struct{}, n), active: map[int64]*ActiveRun{}}
}

// ErrAlreadyActive is returned when a job already has an active run.
var ErrAlreadyActive = errors.New("für diesen Job läuft bereits eine Sicherung")

// Enqueue creates a run record and schedules its execution.
func (r *Runner) Enqueue(ctx context.Context, run *store.Run, params any) error {
	if r.a.Locked() {
		return errors.New("blobfish ist gesperrt (Master-Key nicht geladen)")
	}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		run.Params = string(b)
	} else if run.Params == "" {
		run.Params = "{}"
	}
	r.mu.Lock()
	if run.Kind == store.KindBackup && run.JobID != nil {
		for _, ar := range r.active {
			if ar.Kind == store.KindBackup && ar.JobID == *run.JobID {
				r.mu.Unlock()
				return ErrAlreadyActive
			}
		}
	}
	if err := r.a.Store.CreateRun(ctx, run); err != nil {
		r.mu.Unlock()
		return err
	}
	rctx, cancel := context.WithCancel(context.Background())
	ar := &ActiveRun{ID: run.ID, Kind: run.Kind, cancel: cancel}
	if run.JobID != nil {
		ar.JobID = *run.JobID
	}
	if run.RepositoryID != nil {
		ar.RepoID = *run.RepositoryID
	}
	switch run.Kind {
	case store.KindBackup:
		ar.Backup = &engine.Progress{}
	case store.KindRestore:
		ar.Restore = &engine.RestoreProgress{}
	}
	r.active[run.ID] = ar
	r.mu.Unlock()

	r.wg.Add(1)
	go r.execute(rctx, run.ID, ar) //nolint:gosec // runs outlive the HTTP request that started them
	return nil
}

// Active returns the in-memory state of a run (nil if not active).
func (r *Runner) Active(id int64) *ActiveRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[id]
}

// ActiveForJob reports whether a job has an active backup run.
func (r *Runner) ActiveForJob(jobID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ar := range r.active {
		if ar.JobID == jobID && ar.Kind == store.KindBackup {
			return true
		}
	}
	return false
}

// Cancel requests cancellation.
func (r *Runner) Cancel(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ar := r.active[id]; ar != nil {
		ar.Canceled = true
		ar.cancel()
		return true
	}
	return false
}

// Shutdown cancels all runs and waits for them to finish.
func (r *Runner) Shutdown(timeout time.Duration) {
	r.mu.Lock()
	for _, ar := range r.active {
		ar.Canceled = true
		ar.cancel()
	}
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (r *Runner) execute(ctx context.Context, id int64, ar *ActiveRun) {
	defer r.wg.Done()
	defer func() {
		r.mu.Lock()
		delete(r.active, id)
		r.mu.Unlock()
		ar.cancel()
	}()
	st := r.a.Store
	bg := context.Background()

	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		_ = st.FinishRun(bg, id, store.RunCanceled, "{}", "abgebrochen (in Warteschlange)", "")
		return
	}
	defer func() { <-r.sem }()

	run, err := st.GetRun(bg, id)
	if err != nil {
		r.a.Log.Error("run vanished", "id", id, "err", err)
		return
	}
	_ = st.StartRun(bg, id)
	ar.Started = time.Now()
	logf := func(level, msg string) {
		if level == "debug" {
			r.a.Log.Debug(msg, "run", id)
			return
		}
		_ = st.AppendRunLog(bg, id, level, msg)
		switch level {
		case "error":
			r.a.Log.Error(msg, "run", id)
		case "warn":
			r.a.Log.Warn(msg, "run", id)
		}
	}
	logf("info", fmt.Sprintf("%s gestartet (%s)", run.Kind, run.Trigger))

	var stats any
	var snapID string
	var warn bool
	func() {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("interner Fehler: %v", p)
			}
		}()
		switch run.Kind {
		case store.KindBackup:
			var res *engine.BackupResult
			res, err = r.runBackup(ctx, run, ar, logf)
			if res != nil {
				stats, snapID = res, res.SnapshotID
				warn = res.Errors > 0 || res.IgnoredErrors > 0 || res.Missing > 0 || res.MetaErrors > 0 || res.ShrinkGuard
			}
		case store.KindRestore:
			var res *engine.RestoreResult
			res, err = r.runRestore(ctx, run, ar, logf)
			if res != nil {
				stats = res
				warn = res.Failed > 0
			}
		case store.KindVerify:
			var res *engine.VerifyResult
			res, err = r.runVerify(ctx, run, logf)
			if res != nil {
				stats = res
				if res.Errors > 0 && err == nil {
					err = fmt.Errorf("%d Fehler bei der Verifikation gefunden", res.Errors)
				}
			}
		case store.KindMaintenance:
			err = r.runMaintenance(ctx, run, logf)
		default:
			err = fmt.Errorf("unbekannte Run-Art %q", run.Kind)
		}
	}()

	status := store.RunSuccess
	errMsg := ""
	switch {
	case ar.Canceled || errors.Is(err, context.Canceled):
		status, errMsg = store.RunCanceled, "abgebrochen"
		if run.Kind == store.KindBackup {
			logf("info", "Lauf abgebrochen – es wurde kein Snapshot gespeichert. Bereits übertragene Daten sind von keinem Snapshot referenziert, "+
				"weder sichtbar noch wiederherstellbar und werden von der nächsten Full-Maintenance automatisch entfernt "+
				"(Sicherheitsabstand: frühestens nach 24 Stunden).")
		}
	case err != nil:
		status, errMsg = store.RunFailed, err.Error()
		logf("error", err.Error())
	case warn:
		status = store.RunWarning
	}
	sb, _ := json.Marshal(stats)
	if stats == nil {
		sb = []byte("{}")
	}
	_ = st.FinishRun(bg, id, status, string(sb), errMsg, snapID)
	logf("info", "beendet: "+status)
	r.a.notifyRun(run, status, errMsg)
}

func (r *Runner) repoFor(ctx context.Context, run *store.Run) (*store.Repository, error) {
	if run.RepositoryID == nil {
		return nil, errors.New("kein Repository angegeben")
	}
	return r.a.Store.GetRepository(ctx, *run.RepositoryID)
}

func (r *Runner) runBackup(ctx context.Context, run *store.Run, ar *ActiveRun, logf engine.Logger) (*engine.BackupResult, error) {
	if run.JobID == nil {
		return nil, errors.New("kein Job")
	}
	job, err := r.a.Store.GetJob(ctx, *run.JobID)
	if err != nil {
		return nil, err
	}
	rp, err := r.a.Store.GetRepository(ctx, job.RepositoryID)
	if err != nil {
		return nil, err
	}
	cl, conn, b, err := r.a.ClientForBucket(ctx, job.BucketID)
	if err != nil {
		return nil, err
	}
	rep, release, err := r.a.OpenRepo(ctx, rp)
	if err != nil {
		return nil, err
	}
	defer release()
	lock := r.a.Repos.Lock(rp.ID)
	lock.RLock()
	res, err := engine.Backup(ctx, rep, engine.BackupParams{
		JobID: job.ID, JobName: job.Name, Client: cl, Compat: conn.CompatMode, Endpoint: conn.Endpoint, Bucket: b.Name,
		Prefix: job.Prefix, Includes: engine.ParsePatterns(job.Includes), Excludes: engine.ParsePatterns(job.Excludes),
		BackupTags: job.BackupTags, Parallelism: job.Parallelism, Compression: job.Compression,
		Retention:      engine.RetentionFrom(job.KeepLatest, job.KeepHourly, job.KeepDaily, job.KeepWeekly, job.KeepMonthly, job.KeepAnnual),
		ShrinkGuardPct: job.ShrinkGuard,
		ProtectDays:    r.a.Cfg.ProtectDays,
	}, ar.Backup, logf)
	lock.RUnlock()
	if err != nil {
		return res, err
	}
	// Keep a copy of blobfish's own configuration in the repository (disaster recovery).
	if _, cerr := r.a.BackupConfig(ctx, rep); cerr != nil {
		logf("warn", "Konfigurationssicherung ins Repository fehlgeschlagen: "+cerr.Error())
	} else {
		logf("info", "Konfiguration von blobfish im Repository gesichert")
	}
	// Opportunistic automatic maintenance (kopia decides whether quick/full is due).
	if lock.TryLock() {
		if merr := engine.Maintenance(ctx, rep, "auto", logf); merr != nil {
			logf("warn", "automatische Maintenance fehlgeschlagen: "+merr.Error())
		}
		lock.Unlock()
	}
	r.refreshStats(ctx, rp, logf)
	return res, nil
}

func (r *Runner) refreshStats(ctx context.Context, rp *store.Repository, logf engine.Logger) {
	rep, release, err := r.a.OpenRepo(ctx, rp)
	if err != nil {
		return
	}
	defer release()
	st, err := engine.Stats(ctx, rep, r.a.Repos.BasePath(rp))
	if err != nil {
		logf("warn", "Statistik konnte nicht berechnet werden: "+err.Error())
		return
	}
	b, _ := json.Marshal(st)
	_ = r.a.Store.SetRepoStats(ctx, rp.ID, string(b))
}

func (r *Runner) runRestore(ctx context.Context, run *store.Run, ar *ActiveRun, logf engine.Logger) (*engine.RestoreResult, error) {
	var p engine.RestoreParams
	if err := json.Unmarshal([]byte(run.Params), &p); err != nil {
		return nil, err
	}
	rp, err := r.repoFor(ctx, run)
	if err != nil {
		return nil, err
	}
	cl, conn, b, err := r.a.ClientForBucket(ctx, p.TargetBucket)
	if err != nil {
		return nil, err
	}
	if !b.UseTarget {
		return nil, errors.New("Bucket ist nicht als Restore-Ziel freigegeben")
	}
	rep, release, err := r.a.OpenRepo(ctx, rp)
	if err != nil {
		return nil, err
	}
	defer release()
	lock := r.a.Repos.Lock(rp.ID)
	lock.RLock()
	defer lock.RUnlock()
	mode := "Restore"
	if p.DryRun {
		mode = "Probelauf (Dry-Run)"
	}
	logf("info", fmt.Sprintf("%s nach s3://%s/%s (Konfliktmodus %s)", mode, b.Name, engine.NormalizeTargetPrefix(p.TargetPrefix), p.Conflict))
	res, err := engine.Restore(ctx, rep, p, engine.RestoreTarget{Client: cl, Compat: conn.CompatMode, Bucket: b.Name}, ar.Restore, logf)
	if res != nil {
		logf("info", fmt.Sprintf("%d Objekte (%s): %d hochgeladen, %d übersprungen, %d bereits vorhanden, %d verifiziert, %d fehlgeschlagen",
			res.Files, engine.HumanBytes(res.Bytes), res.Uploaded, res.Skipped, res.Existing, res.Verified, res.Failed))
	}
	return res, err
}

func (r *Runner) runVerify(ctx context.Context, run *store.Run, logf engine.Logger) (*engine.VerifyResult, error) {
	var p struct {
		Percent float64 `json:"percent"`
	}
	_ = json.Unmarshal([]byte(run.Params), &p)
	rp, err := r.repoFor(ctx, run)
	if err != nil {
		return nil, err
	}
	rep, release, err := r.a.OpenRepo(ctx, rp)
	if err != nil {
		return nil, err
	}
	defer release()
	lock := r.a.Repos.Lock(rp.ID)
	lock.RLock()
	defer lock.RUnlock()
	return engine.Verify(ctx, rep, p.Percent, logf)
}

func (r *Runner) runMaintenance(ctx context.Context, run *store.Run, logf engine.Logger) error {
	var p struct {
		Mode string `json:"mode"`
	}
	_ = json.Unmarshal([]byte(run.Params), &p)
	rp, err := r.repoFor(ctx, run)
	if err != nil {
		return err
	}
	rep, release, err := r.a.OpenRepo(ctx, rp)
	if err != nil {
		return err
	}
	defer release()
	lock := r.a.Repos.Lock(rp.ID)
	lock.Lock()
	err = engine.Maintenance(ctx, rep, p.Mode, logf)
	lock.Unlock()
	r.refreshStats(ctx, rp, logf)
	return err
}

// TestConnection checks credentials and lists buckets (or tests a single bucket).
func (a *App) TestConnection(ctx context.Context, c *store.Connection) ([]string, error) {
	cl, err := a.ClientForConnection(c)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	names, err := s3x.ListBuckets(ctx, cl)
	if err != nil {
		return nil, errors.New(s3x.FriendlyError(err))
	}
	return names, nil
}
