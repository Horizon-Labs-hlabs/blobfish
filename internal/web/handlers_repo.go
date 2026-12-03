package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/app"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/cron"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/engine"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/mount"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/repo"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

type repoView struct {
	R        *store.Repository
	Stats    *engine.RepoStats
	Mounted  bool
	Location string
	Jobs     int
}

func (s *Server) repoView(ctx context.Context, r *store.Repository) *repoView {
	v := &repoView{R: r}
	if r.Stats != "" && r.Stats != "{}" {
		var st engine.RepoStats
		if json.Unmarshal([]byte(r.Stats), &st) == nil {
			v.Stats = &st
		}
	}
	if r.Kind == "nfs" {
		v.Mounted = s.A.Mounter.Mounted(r.ID)
		v.Location = fmt.Sprintf("nfs://%s%s (v%s) → /%s", r.NFSServer, r.NFSExport, r.NFSVersion, r.Subdir)
	} else {
		v.Mounted = true
		v.Location = filepath.Join(r.LocalPath, r.Subdir)
	}
	return v
}

func (s *Server) repoList(w http.ResponseWriter, r *http.Request) {
	rs, err := s.A.Store.ListRepositories(r.Context())
	if err != nil {
		s.fail(w, r, err, "/")
		return
	}
	var vs []*repoView
	for _, rp := range rs {
		vs = append(vs, s.repoView(r.Context(), rp))
	}
	s.render(w, r, "repositories", &Page{Title: "Repositories", Nav: "repositories", Data: map[string]any{"Repos": vs, "MountdOK": s.A.Mounter.Available()}})
}

func (s *Server) repoNew(w http.ResponseWriter, r *http.Request) {
	form := url.Values{"kind": {"nfs"}, "nfs_version": {"4.2"}, "subdir": {"blobfish-repo"}, "verify_schedule": {"0 3 * * 0"},
		"verify_percent": {"5"}, "maintenance_schedule": {"30 2 * * *"}, "action": {"create"}, "local_path": {s.A.Cfg.LocalRoot}}
	s.render(w, r, "repository_new", &Page{Title: "Repository einbinden", Nav: "repositories", Form: form, Data: map[string]any{"MountdOK": s.A.Mounter.Available(), "KernelNFS": mount.KernelNFS4(), "LocalRoot": s.A.Cfg.LocalRoot}})
}

func validSubdir(sd string) bool {
	if sd == "" || len(sd) > 200 || strings.HasPrefix(sd, "/") {
		return false
	}
	for _, seg := range strings.Split(sd, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, c := range seg {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
	}
	return true
}

func (s *Server) repoCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rp := &store.Repository{
		Name:                strings.TrimSpace(r.FormValue("name")),
		Kind:                r.FormValue("kind"),
		NFSServer:           strings.TrimSpace(r.FormValue("nfs_server")),
		NFSExport:           strings.TrimSpace(r.FormValue("nfs_export")),
		NFSVersion:          r.FormValue("nfs_version"),
		NFSOptions:          strings.TrimSpace(r.FormValue("nfs_options")),
		LocalPath:           filepath.Clean(strings.TrimSpace(r.FormValue("local_path"))),
		Subdir:              strings.Trim(strings.TrimSpace(r.FormValue("subdir")), "/"),
		VerifySchedule:      strings.TrimSpace(r.FormValue("verify_schedule")),
		MaintenanceSchedule: strings.TrimSpace(r.FormValue("maintenance_schedule")),
	}
	rp.VerifyPercent, _ = strconv.ParseFloat(r.FormValue("verify_percent"), 64)
	action := r.FormValue("action")
	errs := map[string]string{}
	if rp.Name == "" || len(rp.Name) > 100 {
		errs["name"] = "Name erforderlich"
	}
	if !validSubdir(rp.Subdir) {
		errs["subdir"] = "Unterverzeichnis: Zeichen a-z A-Z 0-9 . _ - und /"
	}
	switch rp.Kind {
	case "nfs":
		if err := mount.ValidateServer(rp.NFSServer); err != nil {
			errs["nfs_server"] = err.Error()
		}
		if err := mount.ValidateExport(rp.NFSExport); err != nil {
			errs["nfs_export"] = err.Error()
		}
		if err := mount.ValidateVersion(rp.NFSVersion); err != nil {
			errs["nfs_version"] = err.Error()
		}
		if _, err := mount.ParseOptions(rp.NFSOptions); err != nil {
			errs["nfs_options"] = err.Error()
		}
		if !s.A.Mounter.Available() {
			errs["kind"] = mount.ErrUnavailable.Error()
		}
		rp.LocalPath = ""
	case "local":
		root := s.A.Cfg.LocalRoot
		if !filepath.IsAbs(rp.LocalPath) || (rp.LocalPath != root && !strings.HasPrefix(rp.LocalPath, root+"/")) {
			errs["local_path"] = "Lokaler Pfad muss unterhalb von " + root + " liegen (BLOBFISH_LOCAL_REPO_ROOT)"
		}
	default:
		errs["kind"] = "Typ wählen"
	}
	if err := validateSchedule(rp.VerifySchedule); err != nil {
		errs["verify_schedule"] = err.Error()
	}
	if err := validateSchedule(rp.MaintenanceSchedule); err != nil {
		errs["maintenance_schedule"] = err.Error()
	}
	if rp.VerifyPercent < 0 || rp.VerifyPercent > 100 {
		errs["verify_percent"] = "0–100"
	}
	password := app.NewRepoPassword()
	if action == "connect" {
		password = strings.TrimSpace(r.FormValue("password"))
		if password == "" {
			errs["password"] = "Repository-Passwort aus dem Recovery-Kit angeben"
		}
	}
	if len(errs) > 0 {
		r.Form.Del("password")
		s.render(w, r, "repository_new", &Page{Title: "Repository einbinden", Nav: "repositories", Form: r.Form, Errors: errs, Data: map[string]any{"MountdOK": s.A.Mounter.Available(), "KernelNFS": mount.KernelNFS4(), "LocalRoot": s.A.Cfg.LocalRoot}})
		return
	}
	if err := s.A.Store.SaveRepository(ctx, rp, s.A.SealRepoPassword(password)); err != nil {
		errs["name"] = "Speichern fehlgeschlagen: " + err.Error()
		s.render(w, r, "repository_new", &Page{Title: "Repository einbinden", Nav: "repositories", Form: r.Form, Errors: errs, Data: map[string]any{"MountdOK": s.A.Mounter.Available(), "KernelNFS": mount.KernelNFS4(), "LocalRoot": s.A.Cfg.LocalRoot}})
		return
	}
	opCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var err error
	if action == "connect" {
		err = s.A.Repos.Connect(opCtx, rp, password)
	} else {
		err = s.A.Repos.Create(opCtx, rp, password)
	}
	if err != nil {
		s.A.Repos.Forget(opCtx, rp.ID)
		if rp.Kind == "nfs" {
			_ = s.A.Mounter.Unmount(opCtx, rp.ID)
		}
		_ = s.A.Store.DeleteRepository(ctx, rp.ID)
		errs["form"] = err.Error()
		if errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "permission denied") {
			errs["form"] += " – Der Speicher muss für UID/GID 10001 beschreibbar sein (NFS z. B. all_squash,anonuid=10001,anongid=10001)."
		}
		r.Form.Del("password")
		s.render(w, r, "repository_new", &Page{Title: "Repository einbinden", Nav: "repositories", Form: r.Form, Errors: errs, Data: map[string]any{"MountdOK": s.A.Mounter.Available(), "KernelNFS": mount.KernelNFS4(), "LocalRoot": s.A.Cfg.LocalRoot}})
		return
	}
	_ = s.A.Store.SetRepoFlags(ctx, rp.ID, true, action == "connect")
	s.audit(r, "repository_"+action, rp.Name)
	if action == "connect" {
		s.flash(r, "ok", "Bestehendes Repository verbunden. Snapshots sind unter „Snapshots“ sichtbar.")
	} else {
		s.flash(r, "warn", "Repository angelegt. WICHTIG: Jetzt das Recovery-Kit herunterladen und sicher (offline) aufbewahren!")
	}
	s.refreshStatsAsync(rp.ID)
	s.redirect(w, r, "/repositories/"+itoa(rp.ID))
}

func validateSchedule(expr string) error {
	if expr == "" {
		return nil
	}
	_, err := cron.Parse(expr)
	return err
}

func (s *Server) refreshStatsAsync(id int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		rp, err := s.A.Store.GetRepository(ctx, id)
		if err != nil {
			return
		}
		rep, release, err := s.A.OpenRepo(ctx, rp)
		if err != nil {
			return
		}
		defer release()
		st, err := engine.Stats(ctx, rep, s.A.Repos.BasePath(rp))
		if err != nil {
			s.Log.Warn("stats", "repo", rp.Name, "err", err)
			return
		}
		b, _ := json.Marshal(st)
		_ = s.A.Store.SetRepoStats(ctx, id, string(b))
	}()
}

func (s *Server) loadRepo(w http.ResponseWriter, r *http.Request) *store.Repository {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return nil
	}
	rp, err := s.A.Store.GetRepository(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return nil
	}
	return rp
}

func (s *Server) repoShow(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	v := s.repoView(r.Context(), rp)
	runs, _ := s.A.Store.ListRuns(r.Context(), store.RunFilter{RepositoryID: rp.ID, Limit: 20})
	jobs, _ := s.A.Store.ListJobs(r.Context())
	var repoJobs []*store.Job
	for _, j := range jobs {
		if j.RepositoryID == rp.ID {
			repoJobs = append(repoJobs, j)
		}
	}
	s.render(w, r, "repository", &Page{Title: "Repository " + rp.Name, Nav: "repositories", Data: map[string]any{
		"V": v, "Runs": runs, "Jobs": repoJobs, "Hash": repo.HashAlgorithm, "Enc": repo.EncryptionAlgorithm, "Splitter": repo.SplitterAlgorithm, "ECC": repo.ECCOverheadPercent,
	}})
}

func (s *Server) repoUpdate(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	back := "/repositories/" + itoa(rp.ID)
	vs, ms := strings.TrimSpace(r.FormValue("verify_schedule")), strings.TrimSpace(r.FormValue("maintenance_schedule"))
	pct, _ := strconv.ParseFloat(r.FormValue("verify_percent"), 64)
	opts := strings.TrimSpace(r.FormValue("nfs_options"))
	if err := validateSchedule(vs); err != nil {
		s.fail(w, r, fmt.Errorf("Verifikations-Zeitplan: %w", err), back)
		return
	}
	if err := validateSchedule(ms); err != nil {
		s.fail(w, r, fmt.Errorf("Maintenance-Zeitplan: %w", err), back)
		return
	}
	if _, err := mount.ParseOptions(opts); err != nil {
		s.fail(w, r, err, back)
		return
	}
	if pct < 0 || pct > 100 {
		s.fail(w, r, errors.New("Prozentsatz 0–100"), back)
		return
	}
	if name := strings.TrimSpace(r.FormValue("name")); name != "" && len(name) <= 100 {
		rp.Name = name
	}
	rp.VerifySchedule, rp.MaintenanceSchedule, rp.VerifyPercent, rp.NFSOptions = vs, ms, pct, opts
	now := time.Now()
	rp.NextVerify, _ = app.NextRun(vs, now)
	rp.NextMaintenance, _ = app.NextRun(ms, now)
	if err := s.A.Store.SaveRepository(r.Context(), rp, nil); err != nil {
		s.fail(w, r, err, back)
		return
	}
	s.audit(r, "repository_updated", rp.Name)
	s.flash(r, "ok", "Einstellungen gespeichert.")
	s.redirect(w, r, back)
}

func (s *Server) repoKit(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	if !s.reauth(r) {
		s.fail(w, r, errors.New("Aktuelles Passwort falsch – Recovery-Kit nicht ausgegeben"), "/repositories/"+itoa(rp.ID))
		return
	}
	pw, err := s.A.RepoPassword(rp)
	if err != nil {
		s.fail(w, r, err, "/repositories/"+itoa(rp.ID))
		return
	}
	s.audit(r, "recovery_kit_downloaded", rp.Name)
	var b strings.Builder
	fmt.Fprintf(&b, "BLOBFISH RECOVERY-KIT\n=====================\nErstellt: %s\nRepository: %s (ID %d)\n\n", time.Now().Format(time.RFC3339), rp.Name, rp.ID)
	fmt.Fprintf(&b, "!!! Dieses Dokument enthält das Repository-Passwort. Offline und getrennt vom Backup aufbewahren. !!!\n\n")
	fmt.Fprintf(&b, "Repository-Passwort:\n  %s\n\n", pw)
	if rp.Kind == "nfs" {
		fmt.Fprintf(&b, "Speicherort:\n  NFS-Server:     %s\n  Export:         %s\n  NFS-Version:    %s\n  Optionen:       %s\n  Unterverzeichnis im Export: %s\n\n", rp.NFSServer, rp.NFSExport, rp.NFSVersion, rp.NFSOptions, rp.Subdir)
	} else {
		fmt.Fprintf(&b, "Speicherort:\n  Lokaler Pfad:   %s\n  Unterverzeichnis: %s\n\n", rp.LocalPath, rp.Subdir)
	}
	fmt.Fprintf(&b, "Format: kopia-Repository (Format v3), Hash %s, Verschlüsselung %s, Splitter %s, ECC %d%% Reed-Solomon\n\n", repo.HashAlgorithm, repo.EncryptionAlgorithm, repo.SplitterAlgorithm, repo.ECCOverheadPercent)
	b.WriteString(`WIEDERHERSTELLUNG MIT BLOBFISH (z. B. nach Verlust des Containers / von /data)
  1. blobfish neu installieren und einrichten.
  2. Repositories → „Repository einbinden“ → Aktion „Bestehendes Repository verbinden“.
  3. Speicherort wie oben angeben und das Repository-Passwort eintragen.
  4. S3-Verbindung und Ziel-Bucket anlegen, dann unter „Snapshots“ wiederherstellen.

NOTFALL-WIEDERHERSTELLUNG OHNE BLOBFISH (Standard-kopia-CLI, https://kopia.io)
  mount -t nfs4 <server>:<export> /mnt/x          (bzw. lokalen Pfad verwenden)
  kopia repository connect filesystem --path=/mnt/x/<unterverzeichnis> --readonly
      (Passwort wird abgefragt; nicht-interaktiv: Umgebungsvariable KOPIA_PASSWORD)
  kopia snapshot list --all
  kopia restore <snapshot-id> /ziel/verzeichnis
  Hinweise: Dateinamen sind sicher kodiert ('%' + Hex für Sonderzeichen, '%-' = leeres Segment,
  Suffix '%!' = Objekt mit gleichem Namen wie ein Ordner). Je Ordner enthält '.blobfish-meta'
  (JSON) die Original-Keys und S3-Metadaten (Content-Type, User-Metadata, Tags).
`)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="blobfish-recovery-kit-repo-%d.txt"`, rp.ID))
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) repoKitConfirm(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	_ = s.A.Store.SetRepoFlags(r.Context(), rp.ID, rp.Initialized, true)
	s.audit(r, "recovery_kit_confirmed", rp.Name)
	s.flash(r, "ok", "Aufbewahrung des Recovery-Kits bestätigt.")
	s.redirect(w, r, "/repositories/"+itoa(rp.ID))
}

func (s *Server) repoVerify(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	pct, err := strconv.ParseFloat(r.FormValue("percent"), 64)
	if err != nil || pct < 0 || pct > 100 {
		pct = rp.VerifyPercent
	}
	id := rp.ID
	run := &store.Run{Kind: store.KindVerify, RepositoryID: &id, Title: fmt.Sprintf("Verifikation %s (%.0f%% Inhalte)", rp.Name, pct), Trigger: "manuell"}
	if err := s.A.Runner.Enqueue(r.Context(), run, map[string]any{"percent": pct}); err != nil {
		s.fail(w, r, err, "/repositories/"+itoa(rp.ID))
		return
	}
	s.audit(r, "verify_started", rp.Name)
	s.redirect(w, r, "/runs/"+itoa(run.ID))
}

func (s *Server) repoMaintenance(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	mode := r.FormValue("mode")
	if mode != "quick" && mode != "full" {
		mode = "auto"
	}
	id := rp.ID
	run := &store.Run{Kind: store.KindMaintenance, RepositoryID: &id, Title: "Maintenance (" + mode + ") " + rp.Name, Trigger: "manuell"}
	if err := s.A.Runner.Enqueue(r.Context(), run, map[string]any{"mode": mode}); err != nil {
		s.fail(w, r, err, "/repositories/"+itoa(rp.ID))
		return
	}
	s.audit(r, "maintenance_started", rp.Name+" "+mode)
	s.redirect(w, r, "/runs/"+itoa(run.ID))
}

func (s *Server) repoStats(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	s.refreshStatsAsync(rp.ID)
	s.flash(r, "ok", "Statistik wird im Hintergrund neu berechnet – Seite gleich neu laden.")
	s.redirect(w, r, "/repositories/"+itoa(rp.ID))
}

func (s *Server) repoMount(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	if err := s.A.Repos.EnsureAvailable(r.Context(), rp); err != nil {
		s.fail(w, r, err, "/repositories/"+itoa(rp.ID))
		return
	}
	s.audit(r, "repository_mounted", rp.Name)
	s.flash(r, "ok", "Speicher eingebunden.")
	s.redirect(w, r, "/repositories/"+itoa(rp.ID))
}

func (s *Server) repoUnmount(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	lock := s.A.Repos.Lock(rp.ID)
	if !lock.TryLock() {
		s.fail(w, r, errors.New("Repository wird gerade verwendet"), "/repositories/"+itoa(rp.ID))
		return
	}
	defer lock.Unlock()
	if err := s.A.Repos.Close(r.Context(), rp.ID); err != nil {
		s.fail(w, r, err, "/repositories/"+itoa(rp.ID))
		return
	}
	if err := s.A.Mounter.Unmount(r.Context(), rp.ID); err != nil {
		s.fail(w, r, err, "/repositories/"+itoa(rp.ID))
		return
	}
	s.audit(r, "repository_unmounted", rp.Name)
	s.flash(r, "ok", "Speicher ausgehängt. Er wird bei der nächsten Verwendung automatisch wieder eingebunden.")
	s.redirect(w, r, "/repositories/"+itoa(rp.ID))
}

func (s *Server) repoDelete(w http.ResponseWriter, r *http.Request) {
	rp := s.loadRepo(w, r)
	if rp == nil {
		return
	}
	back := "/repositories/" + itoa(rp.ID)
	if !s.reauth(r) {
		s.fail(w, r, errors.New("Aktuelles Passwort falsch"), back)
		return
	}
	if r.FormValue("confirm_name") != rp.Name {
		s.fail(w, r, errors.New("Zur Bestätigung den Namen des Repositories exakt eingeben"), back)
		return
	}
	if err := s.A.Store.DeleteRepository(r.Context(), rp.ID); err != nil {
		s.fail(w, r, errors.New("Repository wird noch von Backup-Jobs verwendet"), back)
		return
	}
	s.A.Repos.Forget(r.Context(), rp.ID)
	if rp.Kind == "nfs" {
		_ = s.A.Mounter.Unmount(r.Context(), rp.ID)
	}
	s.audit(r, "repository_removed", rp.Name)
	s.flash(r, "ok", "Repository-Registrierung entfernt. Die Backup-Daten auf dem Speicher wurden NICHT gelöscht.")
	s.redirect(w, r, "/repositories")
}
