package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/app"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/engine"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3fs"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

type jobRow struct {
	J       *store.Job
	Bucket  *store.Bucket
	Repo    *store.Repository
	Last    *store.Run
	Running bool
}

func (s *Server) jobRows(r *http.Request) ([]jobRow, error) {
	ctx := r.Context()
	jobs, err := s.A.Store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	var rows []jobRow
	for _, j := range jobs {
		row := jobRow{J: j, Running: s.A.Runner.ActiveForJob(j.ID)}
		row.Bucket, _ = s.A.Store.GetBucket(ctx, j.BucketID)
		row.Repo, _ = s.A.Store.GetRepository(ctx, j.RepositoryID)
		row.Last, _ = s.A.Store.LastRunForJob(ctx, j.ID)
		rows = append(rows, row)
	}
	return rows, nil
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.jobRows(r)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	repos, _ := s.A.Store.ListRepositories(ctx)
	var rvs []*repoView
	problems, err := s.A.Health(ctx, time.Now())
	if err != nil {
		s.Log.Error("health", "err", err)
	}
	for _, rp := range repos {
		rvs = append(rvs, s.repoView(ctx, rp))
		if rp.Kind == "nfs" && !s.A.Mounter.Available() {
			problems = append(problems, app.Problem{Severity: "error", Text: "NFS-Repository „" + rp.Name + "“: Mount-Helper nicht verfügbar (cap_add: SYS_ADMIN?).", Link: "/repositories/" + itoa(rp.ID)})
		}
	}
	notifyOK := false
	if ns, sec, err := s.A.NotifyConfig(ctx); err == nil {
		notifyOK = ns.Enabled(sec)
	}
	conns, _ := s.A.Store.ListConnections(ctx)
	buckets, _ := s.A.Store.ListBuckets(ctx, 0)
	runs, _ := s.A.Store.ListRuns(ctx, store.RunFilter{Limit: 12})
	s.render(w, r, "dashboard", &Page{Title: "Übersicht", Nav: "dashboard", Data: map[string]any{
		"Jobs": rows, "Repos": rvs, "Runs": runs, "Problems": problems, "NotifyOK": notifyOK, "NConns": len(conns), "NBuckets": len(buckets),
	}})
}

func (s *Server) jobList(w http.ResponseWriter, r *http.Request) {
	rows, err := s.jobRows(r)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.render(w, r, "jobs", &Page{Title: "Backup-Jobs", Nav: "jobs", Data: rows})
}

type jobForm struct {
	ProtectDays   int
	ShrinkPending bool
	ClonedFrom    string // name of the original when the form is prefilled from another job
	J             *store.Job
	Buckets       []*store.Bucket
	Repos         []*store.Repository
	Runs          []*store.Run
}

func (s *Server) jobFormData(r *http.Request, j *store.Job) *jobForm {
	ctx := r.Context()
	all, _ := s.A.Store.ListBuckets(ctx, 0)
	var src []*store.Bucket
	for _, b := range all {
		// an existing job keeps its bucket even if it is no longer released as a source; new jobs (and clones) cannot use it
		if b.UseSource || (j.ID > 0 && b.ID == j.BucketID) {
			src = append(src, b)
		}
	}
	repos, _ := s.A.Store.ListRepositories(ctx)
	f := &jobForm{J: j, Buckets: src, Repos: repos, ProtectDays: s.A.Cfg.ProtectDays}
	if j.ID > 0 {
		f.Runs, _ = s.A.Store.ListRuns(ctx, store.RunFilter{JobID: j.ID, Limit: 20})
		f.ShrinkPending = s.shrinkPending(ctx, j)
	}
	return f
}

func (s *Server) jobNew(w http.ResponseWriter, r *http.Request) {
	j := &store.Job{Enabled: true, ShrinkGuard: 50, Schedule: "0 1 * * *", KeepLatest: 10, KeepDaily: 14, KeepWeekly: 8, KeepMonthly: 12, KeepAnnual: 3, Compression: "zstd", Parallelism: 8}
	s.render(w, r, "job", &Page{Title: "Neuer Backup-Job", Nav: "jobs", Data: s.jobFormData(r, j)})
}

func (s *Server) jobEdit(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.A.Store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, "job", &Page{Title: "Backup-Job " + j.Name, Nav: "jobs", Data: s.jobFormData(r, j)})
}

// jobClone opens the form for a new job prefilled with the settings of an existing one.
// Nothing is stored until the form is submitted.
func (s *Server) jobClone(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	src, err := s.A.Store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	jobs, err := s.A.Store.ListJobs(r.Context())
	if err != nil {
		s.fail(w, r, err, "/jobs")
		return
	}
	taken := map[string]bool{}
	for _, o := range jobs {
		taken[o.Name] = true
	}
	j := *src
	j.ID, j.NextRun, j.CreatedAt = 0, nil, time.Time{}
	j.Name = cloneName(src.Name, taken)
	f := s.jobFormData(r, &j)
	f.ClonedFrom = src.Name
	s.render(w, r, "job", &Page{Title: "Job klonen", Nav: "jobs", Data: f})
}

const maxJobName = 100 // bytes

// cloneName returns "<name> (Kopie)", "<name> (Kopie 2)", … – the first one not taken, within maxJobName.
func cloneName(name string, taken map[string]bool) string {
	for n := 1; ; n++ {
		suffix := " (Kopie)"
		if n > 1 {
			suffix = fmt.Sprintf(" (Kopie %d)", n)
		}
		base := name
		for len(base)+len(suffix) > maxJobName {
			_, size := utf8.DecodeLastRuneInString(base)
			base = base[:len(base)-size]
		}
		if c := strings.TrimSpace(base) + suffix; !taken[c] {
			return c
		}
	}
}

// retentionParts lists the active retention rules of a job ("10 letzte", "7 täglich"); unused rules are left out.
func retentionParts(j *store.Job) []string {
	var out []string
	for _, r := range []struct {
		n    int
		text string
	}{{j.KeepLatest, "letzte"}, {j.KeepHourly, "stündlich"}, {j.KeepDaily, "täglich"}, {j.KeepWeekly, "wöchentlich"}, {j.KeepMonthly, "monatlich"}, {j.KeepAnnual, "jährlich"}} {
		if r.n > 0 {
			out = append(out, strconv.Itoa(r.n)+" "+r.text)
		}
	}
	return out
}

var compressions = map[string]bool{"zstd": true, "zstd-fastest": true, "zstd-better-compression": true, "s2-default": true, "none": true}

func (s *Server) jobSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	j := &store.Job{}
	if r.PathValue("id") != "" {
		id, err := pathID(r, "id")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if j, err = s.A.Store.GetJob(ctx, id); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	oldSchedule, oldBucket := j.Schedule, j.BucketID
	j.Name = strings.TrimSpace(r.FormValue("name"))
	j.BucketID, _ = strconv.ParseInt(r.FormValue("bucket_id"), 10, 64)
	repoID, _ := strconv.ParseInt(r.FormValue("repository_id"), 10, 64)
	j.Prefix = s3fs.NormalizePrefix(strings.TrimSpace(r.FormValue("prefix")))
	j.Includes = strings.TrimSpace(r.FormValue("includes"))
	j.Excludes = strings.TrimSpace(r.FormValue("excludes"))
	j.Schedule = strings.TrimSpace(r.FormValue("schedule"))
	j.Enabled = formBool(r, "enabled")
	j.KeepLatest = formInt(r, "keep_latest", 10)
	j.KeepHourly = formInt(r, "keep_hourly", 0)
	j.KeepDaily = formInt(r, "keep_daily", 0)
	j.KeepWeekly = formInt(r, "keep_weekly", 0)
	j.KeepMonthly = formInt(r, "keep_monthly", 0)
	j.KeepAnnual = formInt(r, "keep_annual", 0)
	j.Compression = r.FormValue("compression")
	j.Parallelism = formInt(r, "parallelism", 8)
	j.BackupTags = formBool(r, "backup_tags")
	j.ShrinkGuard = formInt(r, "shrink_guard", 50)

	errs := map[string]string{}
	if j.Name == "" || len(j.Name) > maxJobName {
		errs["name"] = "Name erforderlich"
	}
	if b, err := s.A.Store.GetBucket(ctx, j.BucketID); err != nil || (!b.UseSource && b.ID != oldBucket) {
		errs["bucket_id"] = "Quell-Bucket wählen"
	}
	if j.ID > 0 && repoID != j.RepositoryID {
		errs["repository_id"] = "Das Repository eines bestehenden Jobs kann nicht geändert werden (neuen Job anlegen)"
	}
	j.RepositoryID = repoID
	if rp, err := s.A.Store.GetRepository(ctx, repoID); err != nil || !rp.Initialized {
		errs["repository_id"] = "Initialisiertes Repository wählen"
	}
	if len(j.Prefix) > 1024 {
		errs["prefix"] = "Prefix zu lang"
	}
	if err := s3fs.ValidatePatterns(engine.ParsePatterns(j.Includes)); err != nil {
		errs["includes"] = err.Error()
	}
	if err := s3fs.ValidatePatterns(engine.ParsePatterns(j.Excludes)); err != nil {
		errs["excludes"] = err.Error()
	}
	if err := validateSchedule(j.Schedule); err != nil {
		errs["schedule"] = err.Error()
	}
	for _, k := range []int{j.KeepLatest, j.KeepHourly, j.KeepDaily, j.KeepWeekly, j.KeepMonthly, j.KeepAnnual} {
		if k < 0 || k > 10000 {
			errs["retention"] = "Aufbewahrungswerte 0–10000"
		}
	}
	if j.KeepLatest+j.KeepHourly+j.KeepDaily+j.KeepWeekly+j.KeepMonthly+j.KeepAnnual == 0 {
		errs["retention"] = "Mindestens ein Aufbewahrungswert muss > 0 sein"
	}
	if !compressions[j.Compression] {
		errs["compression"] = "Ungültige Kompression"
	}
	if j.ShrinkGuard < 0 || j.ShrinkGuard > 99 {
		errs["shrink_guard"] = "0–99"
	}
	if j.Parallelism < 1 || j.Parallelism > 64 {
		errs["parallelism"] = "1–64"
	}
	if len(errs) > 0 {
		s.render(w, r, "job", &Page{Title: "Backup-Job", Nav: "jobs", Data: s.jobFormData(r, j), Errors: errs})
		return
	}
	if j.Schedule != oldSchedule || j.NextRun == nil {
		j.NextRun, _ = app.NextRun(j.Schedule, time.Now())
	}
	if !j.Enabled {
		j.NextRun = nil
	}
	isNew := j.ID == 0
	if err := s.A.Store.SaveJob(ctx, j); err != nil {
		errs["name"] = "Speichern fehlgeschlagen: " + err.Error()
		s.render(w, r, "job", &Page{Title: "Backup-Job", Nav: "jobs", Data: s.jobFormData(r, j), Errors: errs})
		return
	}
	if isNew {
		s.audit(r, "job_created", j.Name)
	} else {
		s.audit(r, "job_updated", j.Name)
	}
	s.flash(r, "ok", "Job gespeichert.")
	s.redirect(w, r, "/jobs/"+itoa(j.ID))
}

func (s *Server) jobRun(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.A.Store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	jid, rid := j.ID, j.RepositoryID
	run := &store.Run{Kind: store.KindBackup, JobID: &jid, RepositoryID: &rid, Title: "Backup " + j.Name, Trigger: "manuell"}
	if err := s.A.Runner.Enqueue(r.Context(), run, nil); err != nil {
		s.fail(w, r, err, "/jobs/"+itoa(id))
		return
	}
	s.audit(r, "backup_started", j.Name)
	s.redirect(w, r, "/runs/"+itoa(run.ID))
}

func (s *Server) jobDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.A.Store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.A.Runner.ActiveForJob(id) {
		s.fail(w, r, errors.New("Job läuft gerade"), "/jobs/"+itoa(id))
		return
	}
	if err := s.A.Store.DeleteJob(r.Context(), id); err != nil {
		s.fail(w, r, err, "/jobs/"+itoa(id))
		return
	}
	s.audit(r, "job_deleted", j.Name)
	s.flash(r, "ok", "Job gelöscht. Vorhandene Snapshots bleiben im Repository erhalten und sind weiterhin wiederherstellbar.")
	s.redirect(w, r, "/jobs")
}

// jobRetention applies the job's (possibly changed) retention rules immediately.
// With dry_run it only reports how many snapshots would be removed.
func (s *Server) jobRetention(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.A.Store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/jobs/" + itoa(id)
	if s.A.Runner.ActiveForJob(id) {
		s.fail(w, r, errors.New("Job läuft gerade – bitte nach dem Backup erneut versuchen"), back)
		return
	}
	b, err := s.A.Store.GetBucket(r.Context(), j.BucketID)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	rp, err := s.A.Store.GetRepository(r.Context(), j.RepositoryID)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	defer release()
	lock := s.A.Repos.Lock(rp.ID)
	lock.RLock()
	defer lock.RUnlock()
	dry := formBool(r, "dry_run")
	if !dry && !s.reauth(r) {
		s.fail(w, r, errors.New("Zum Anwenden der Aufbewahrung das aktuelle Passwort angeben"), back)
		return
	}
	n, prot, err := engine.ApplyRetention(r.Context(), rep, engine.SourceFor(j.ID, b.Name, j.Prefix),
		engine.RetentionFrom(j.KeepLatest, j.KeepHourly, j.KeepDaily, j.KeepWeekly, j.KeepMonthly, j.KeepAnnual), s.A.Cfg.ProtectDays, dry)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	protMsg := ""
	if prot > 0 {
		protMsg = fmt.Sprintf(" %d weitere(r) bleibt/bleiben wegen der Schutzfrist (%d Tage) erhalten.", prot, s.A.Cfg.ProtectDays)
	}
	if dry {
		s.flash(r, "warn", fmt.Sprintf("Vorschau: %d Snapshot(s) würden mit den aktuellen Regeln entfernt.%s", n, protMsg))
	} else {
		s.audit(r, "retention_applied", fmt.Sprintf("%s: %d Snapshot(s) entfernt, %d geschützt", j.Name, n, prot))
		s.flash(r, "ok", fmt.Sprintf("%d Snapshot(s) entfernt.%s Der Speicher wird bei der nächsten Full-Maintenance freigegeben.", n, protMsg))
	}
	s.redirect(w, r, back)
}

// shrinkPending reports whether the job's source has a snapshot flagged by the shrink guard.
func (s *Server) shrinkPending(ctx context.Context, j *store.Job) bool {
	b, err := s.A.Store.GetBucket(ctx, j.BucketID)
	if err != nil {
		return false
	}
	rp, err := s.A.Store.GetRepository(ctx, j.RepositoryID)
	if err != nil {
		return false
	}
	rep, release, err := s.A.OpenRepo(ctx, rp)
	if err != nil {
		return false
	}
	defer release()
	p, _ := engine.ShrinkPending(ctx, rep, engine.SourceFor(j.ID, b.Name, j.Prefix))
	return p
}

// jobAcceptShrink confirms a flagged (much smaller/empty) snapshot as the new normal size.
func (s *Server) jobAcceptShrink(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/jobs/" + itoa(id)
	if !s.reauth(r) {
		s.fail(w, r, errors.New("Aktuelles Passwort falsch"), back)
		return
	}
	j, err := s.A.Store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.A.Store.GetBucket(r.Context(), j.BucketID)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	rp, err := s.A.Store.GetRepository(r.Context(), j.RepositoryID)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	defer release()
	n, err := engine.AcceptShrink(r.Context(), rep, engine.SourceFor(j.ID, b.Name, j.Prefix))
	if err != nil {
		s.fail(w, r, err, back)
		return
	}
	s.audit(r, "shrink_accepted", fmt.Sprintf("%s: %d Snapshot(s)", j.Name, n))
	s.flash(r, "ok", "Neue Größe bestätigt. Die Aufbewahrung greift ab dem nächsten Backup wieder.")
	s.redirect(w, r, back)
}

// ---------- runs ----------

func (s *Server) runList(w http.ResponseWriter, r *http.Request) {
	f := store.RunFilter{Limit: 200, Kind: r.URL.Query().Get("kind")}
	if f.Kind != "" && f.Kind != store.KindBackup && f.Kind != store.KindRestore && f.Kind != store.KindVerify && f.Kind != store.KindMaintenance {
		f.Kind = ""
	}
	runs, err := s.A.Store.ListRuns(r.Context(), f)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.render(w, r, "runs", &Page{Title: "Verlauf", Nav: "runs", Data: map[string]any{"Runs": runs, "Kind": f.Kind}})
}

type runView struct {
	Run      *store.Run
	Logs     []store.LogLine
	Live     *liveView
	Backup   *engine.BackupResult
	Restore  *engine.RestoreResult
	Verify   *engine.VerifyResult
	Params   *engine.RestoreParams
	Snapshot string
}

type liveView struct {
	Active        bool
	Kind          string
	Elapsed       string
	HashedBytes   int64
	CachedBytes   int64
	UploadedBytes int64
	HashedFiles   int64
	CachedFiles   int64
	Errors        int64
	CurrentDir    string
	Files         int64
	Done          int64
	Bytes         int64
	DoneBytes     int64
	Failed        int64
}

func (s *Server) live(id int64) *liveView {
	ar := s.A.Runner.Active(id)
	if ar == nil {
		return &liveView{}
	}
	lv := &liveView{Active: true, Kind: ar.Kind}
	if !ar.Started.IsZero() {
		lv.Elapsed = time.Since(ar.Started).Round(time.Second).String()
	}
	if p := ar.Backup; p != nil {
		lv.HashedBytes, lv.CachedBytes, lv.UploadedBytes = p.HashedBytes.Load(), p.CachedBytes.Load(), p.UploadedBytes.Load()
		lv.HashedFiles, lv.CachedFiles, lv.Errors = p.HashedFiles.Load(), p.CachedFiles.Load(), p.Errors.Load()
		lv.CurrentDir = p.CurrentDir()
	}
	if p := ar.Restore; p != nil {
		lv.Files, lv.Done, lv.Bytes, lv.DoneBytes, lv.Failed = p.Files.Load(), p.Done.Load(), p.Bytes.Load(), p.DoneBytes.Load(), p.Failed.Load()
	}
	return lv
}

func (s *Server) runShow(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.A.Store.GetRun(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	v := &runView{Run: run, Live: s.live(id)}
	v.Logs, _ = s.A.Store.RunLogs(r.Context(), id, 1000)
	switch run.Kind {
	case store.KindBackup:
		v.Backup = &engine.BackupResult{}
		_ = json.Unmarshal([]byte(run.Stats), v.Backup)
	case store.KindRestore:
		v.Restore = &engine.RestoreResult{}
		_ = json.Unmarshal([]byte(run.Stats), v.Restore)
		v.Params = &engine.RestoreParams{}
		_ = json.Unmarshal([]byte(run.Params), v.Params)
	case store.KindVerify:
		v.Verify = &engine.VerifyResult{}
		_ = json.Unmarshal([]byte(run.Stats), v.Verify)
	}
	s.render(w, r, "run", &Page{Title: run.Title, Nav: "runs", Data: v})
}

func (s *Server) runLive(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	lv := s.live(id)
	if !lv.Active {
		w.Header().Set("X-Run-Finished", "1")
	}
	s.renderFragment(w, "run", "live", lv)
}

func (s *Server) runCancel(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.A.Runner.Cancel(id) {
		s.audit(r, "run_canceled", itoa(id))
		s.flash(r, "warn", "Abbruch angefordert.")
	}
	s.redirect(w, r, "/runs/"+itoa(id))
}

func (s *Server) runRetry(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.A.Store.GetRun(r.Context(), id)
	if err != nil || run.Kind != store.KindRestore {
		http.NotFound(w, r)
		return
	}
	var p engine.RestoreParams
	var res engine.RestoreResult
	_ = json.Unmarshal([]byte(run.Params), &p)
	_ = json.Unmarshal([]byte(run.Stats), &res)
	if len(res.FailedPaths) == 0 {
		s.fail(w, r, errors.New("Keine fehlgeschlagenen Objekte vorhanden"), "/runs/"+itoa(id))
		return
	}
	p.Items = res.FailedPaths
	p.DryRun = false
	if p.Conflict != engine.ConflictSkip && !s.reauth(r) {
		s.fail(w, r, errors.New("Der ursprüngliche Restore überschreibt vorhandene Objekte – dafür das aktuelle Passwort angeben"), "/runs/"+itoa(id))
		return
	}
	nr := &store.Run{Kind: store.KindRestore, RepositoryID: run.RepositoryID, Title: "Wiederholung: " + run.Title, Trigger: "manuell"}
	if err := s.A.Runner.Enqueue(r.Context(), nr, p); err != nil {
		s.fail(w, r, err, "/runs/"+itoa(id))
		return
	}
	s.audit(r, "restore_retry", itoa(id))
	s.redirect(w, r, "/runs/"+itoa(nr.ID))
}
