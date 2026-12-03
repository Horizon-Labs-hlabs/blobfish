package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/engine"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3fs"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

var snapIDRe = regexp.MustCompile(`^[0-9a-f]{8,128}$`)

func (s *Server) snapRepo(w http.ResponseWriter, r *http.Request) *store.Repository {
	id, err := pathID(r, "repo")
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

func (s *Server) snapRepos(w http.ResponseWriter, r *http.Request) {
	repos, _ := s.A.Store.ListRepositories(r.Context())
	if len(repos) == 1 {
		s.redirect(w, r, "/snapshots/"+itoa(repos[0].ID))
		return
	}
	s.render(w, r, "snapshots", &Page{Title: "Snapshots", Nav: "snapshots", Data: map[string]any{"Repos": repos}})
}

func (s *Server) snapSources(w http.ResponseWriter, r *http.Request) {
	rp := s.snapRepo(w, r)
	if rp == nil {
		return
	}
	repos, _ := s.A.Store.ListRepositories(r.Context())
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		s.render(w, r, "snapshots", &Page{Title: "Snapshots", Nav: "snapshots", Data: map[string]any{"Repos": repos, "Repo": rp, "Error": err.Error()}})
		return
	}
	defer release()
	srcs, err := engine.ListSources(r.Context(), rep)
	data := map[string]any{"Repos": repos, "Repo": rp, "Sources": srcs}
	if err != nil {
		data["Error"] = err.Error()
	}
	s.render(w, r, "snapshots", &Page{Title: "Snapshots – " + rp.Name, Nav: "snapshots", Data: data})
}

func sourceFromQuery(q url.Values) (snapshot.SourceInfo, error) {
	si := snapshot.SourceInfo{Host: q.Get("h"), UserName: q.Get("u"), Path: q.Get("p")}
	if si.Host == "" || si.UserName == "" || si.Path == "" || len(si.Path) > 2048 {
		return si, errors.New("ungültige Quelle")
	}
	return si, nil
}

func sourceQuery(si snapshot.SourceInfo) string {
	return url.Values{"h": {si.Host}, "u": {si.UserName}, "p": {si.Path}}.Encode()
}

func (s *Server) snapList(w http.ResponseWriter, r *http.Request) {
	rp := s.snapRepo(w, r)
	if rp == nil {
		return
	}
	si, err := sourceFromQuery(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		s.fail(w, r, err, "/snapshots")
		return
	}
	defer release()
	var rpol *policy.RetentionPolicy
	if jid, ok := strings.CutPrefix(si.UserName, "job"); ok {
		if id, err := strconv.ParseInt(jid, 10, 64); err == nil {
			if j, err := s.A.Store.GetJob(r.Context(), id); err == nil {
				p := engine.RetentionFrom(j.KeepLatest, j.KeepHourly, j.KeepDaily, j.KeepWeekly, j.KeepMonthly, j.KeepAnnual)
				rpol = &p
			}
		}
	}
	snaps, err := engine.ListSnapshots(r.Context(), rep, si, rpol)
	if err != nil {
		s.fail(w, r, err, "/snapshots/"+itoa(rp.ID))
		return
	}
	s.render(w, r, "snapshot_list", &Page{Title: "Snapshots von " + si.Path, Nav: "snapshots", Data: map[string]any{"Repo": rp, "Source": si, "Snaps": snaps}})
}

type crumb struct {
	Name string
	Path string
}

func (s *Server) snapContext(w http.ResponseWriter, r *http.Request) (*store.Repository, string, bool) {
	rp := s.snapRepo(w, r)
	if rp == nil {
		return nil, "", false
	}
	sid := r.PathValue("snap")
	if !snapIDRe.MatchString(sid) {
		http.NotFound(w, r)
		return nil, "", false
	}
	return rp, sid, true
}

func (s *Server) snapBrowse(w http.ResponseWriter, r *http.Request) {
	rp, sid, ok := s.snapContext(w, r)
	if !ok {
		return
	}
	p := r.URL.Query().Get("path")
	segs, err := s3fs.SplitPath(p)
	if err != nil {
		http.Error(w, "ungültiger Pfad", http.StatusBadRequest)
		return
	}
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		s.fail(w, r, err, "/snapshots")
		return
	}
	defer release()
	m, err := engine.LoadSnapshot(r.Context(), rep, sid)
	if err != nil {
		s.fail(w, r, err, "/snapshots/"+itoa(rp.ID))
		return
	}
	entries, sc, err := engine.Browse(r.Context(), rep, m, strings.Join(segs, "/"))
	if err != nil {
		s.fail(w, r, err, "/snapshots/"+itoa(rp.ID)+"/s/"+sid)
		return
	}
	info := engine.SnapshotInfoOf(m)
	crumbs := []crumb{{Name: "s3://" + info.Bucket + "/" + info.Prefix, Path: ""}}
	for i := range segs {
		d, _ := s3fs.DecodeSegment(segs[i])
		crumbs = append(crumbs, crumb{Name: d, Path: strings.Join(segs[:i+1], "/")})
	}
	keyPrefix := info.Prefix
	if sc != nil {
		keyPrefix = sc.Prefix
	}
	s.render(w, r, "browse", &Page{Title: "Snapshot durchsuchen", Nav: "snapshots", Data: map[string]any{
		"Repo": rp, "Info": info, "Entries": entries, "Path": strings.Join(segs, "/"), "Crumbs": crumbs, "KeyPrefix": keyPrefix,
	}})
}

func validItems(items []string) ([]string, error) {
	if len(items) > 10000 {
		return nil, errors.New("zu viele Einträge ausgewählt")
	}
	for _, it := range items {
		if _, err := s3fs.SplitPath(it); err != nil || it == "" {
			return nil, fmt.Errorf("ungültige Auswahl")
		}
	}
	return items, nil
}

func (s *Server) restoreForm(w http.ResponseWriter, r *http.Request) {
	rp, sid, ok := s.snapContext(w, r)
	if !ok {
		return
	}
	base := r.FormValue("path")
	if _, err := s3fs.SplitPath(base); err != nil {
		http.Error(w, "ungültiger Pfad", 400)
		return
	}
	items, err := validItems(r.Form["item"])
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		s.fail(w, r, err, "/snapshots")
		return
	}
	defer release()
	m, err := engine.LoadSnapshot(r.Context(), rep, sid)
	if err != nil {
		s.fail(w, r, err, "/snapshots/"+itoa(rp.ID))
		return
	}
	info := engine.SnapshotInfoOf(m)
	segs, _ := s3fs.SplitPath(base)
	rel, _ := s3fs.DecodePath(segs)
	origPrefix := info.Prefix
	if rel != "" {
		origPrefix += rel + "/"
	}
	var names []string
	for _, it := range items {
		ss, _ := s3fs.SplitPath(it)
		d, _ := s3fs.DecodePath(ss)
		names = append(names, d)
	}
	all, _ := s.A.Store.ListBuckets(r.Context(), 0)
	var targets []*store.Bucket
	var origBucket int64
	for _, b := range all {
		if b.UseTarget {
			targets = append(targets, b)
			if b.Name == info.Bucket && origBucket == 0 {
				origBucket = b.ID
			}
		}
	}
	s.render(w, r, "restore", &Page{Title: "Wiederherstellen", Nav: "snapshots", Data: map[string]any{
		"Repo": rp, "Info": info, "Base": base, "Items": items, "Names": names, "OrigPrefix": origPrefix,
		"Targets": targets, "OrigBucket": origBucket, "SnapID": sid,
	}})
}

func (s *Server) restoreStart(w http.ResponseWriter, r *http.Request) {
	rp, sid, ok := s.snapContext(w, r)
	if !ok {
		return
	}
	base := r.FormValue("path")
	if _, err := s3fs.SplitPath(base); err != nil {
		http.Error(w, "ungültiger Pfad", 400)
		return
	}
	items, err := validItems(r.Form["item"])
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	tb, _ := strconv.ParseInt(r.FormValue("target_bucket"), 10, 64)
	b, err := s.A.Store.GetBucket(r.Context(), tb)
	back := "/snapshots/" + itoa(rp.ID) + "/s/" + sid + "?path=" + url.QueryEscape(base)
	if err != nil || !b.UseTarget {
		s.fail(w, r, errors.New("Ziel-Bucket wählen (muss als Restore-Ziel freigegeben sein)"), back)
		return
	}
	conflict := r.FormValue("conflict")
	switch conflict {
	case engine.ConflictOverwrite, engine.ConflictSkip, engine.ConflictIfDiff:
	default:
		conflict = engine.ConflictSkip
	}
	if conflict != engine.ConflictSkip && !formBool(r, "dry_run") && !s.reauth(r) {
		s.fail(w, r, errors.New("Dieser Konfliktmodus kann vorhandene Objekte im Ziel ersetzen – dafür das aktuelle Passwort angeben"), back)
		return
	}
	prefix := strings.TrimSpace(r.FormValue("target_prefix"))
	if len(prefix) > 1024 {
		s.fail(w, r, errors.New("Ziel-Prefix zu lang"), back)
		return
	}
	p := engine.RestoreParams{
		SnapshotID: sid, Base: base, Items: items, TargetBucket: tb, TargetPrefix: prefix, Conflict: conflict,
		DryRun: formBool(r, "dry_run"), VerifyAfter: formBool(r, "verify"), RestoreTags: formBool(r, "restore_tags"),
		Parallelism: max(1, min(64, formInt(r, "parallelism", 8))),
	}
	id := rp.ID
	title := fmt.Sprintf("Restore nach %s/%s", b.Name, engine.NormalizeTargetPrefix(prefix))
	if p.DryRun {
		title = "Probelauf: " + title
	}
	run := &store.Run{Kind: store.KindRestore, RepositoryID: &id, Title: title, Trigger: "manuell"}
	if err := s.A.Runner.Enqueue(r.Context(), run, p); err != nil {
		s.fail(w, r, err, back)
		return
	}
	s.audit(r, "restore_started", fmt.Sprintf("snapshot %s path %q → %s/%s dry=%v", sid, base, b.Name, prefix, p.DryRun))
	s.redirect(w, r, "/runs/"+itoa(run.ID))
}

func (s *Server) downloadTar(w http.ResponseWriter, r *http.Request) {
	rp, sid, ok := s.snapContext(w, r)
	if !ok {
		return
	}
	base := r.FormValue("path")
	if _, err := s3fs.SplitPath(base); err != nil {
		http.Error(w, "ungültiger Pfad", 400)
		return
	}
	items, err := validItems(r.Form["item"])
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	rep, release, err := s.A.OpenRepo(ctx, rp)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer release()
	m, err := engine.LoadSnapshot(ctx, rep, sid)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	lock := s.A.Repos.Lock(rp.ID)
	lock.RLock()
	defer lock.RUnlock()
	s.audit(r, "download_tar", fmt.Sprintf("snapshot %s path %q items %d", sid, base, len(items)))
	name := fmt.Sprintf("blobfish-%s-%s.tar.gz", sid[:min(8, len(sid))], time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if err := engine.WriteTarGz(ctx, rep, m, base, items, w); err != nil {
		s.Log.Error("tar download failed", "err", err)
		// headers are already sent; abort the connection so the client sees a broken archive
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) downloadFile(w http.ResponseWriter, r *http.Request) {
	rp, sid, ok := s.snapContext(w, r)
	if !ok {
		return
	}
	p := r.URL.Query().Get("path")
	segs, err := s3fs.SplitPath(p)
	if err != nil || len(segs) == 0 {
		http.Error(w, "ungültiger Pfad", 400)
		return
	}
	rep, release, err := s.A.OpenRepo(r.Context(), rp)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer release()
	m, err := engine.LoadSnapshot(r.Context(), rep, sid)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	rd, f, _, err := engine.OpenFile(r.Context(), rep, m, strings.Join(segs, "/"))
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	defer rd.Close()
	s.audit(r, "download_file", fmt.Sprintf("snapshot %s path %q", sid, p))
	dec, _ := s3fs.DecodeSegment(segs[len(segs)-1])
	fname := path.Base(strings.ReplaceAll(dec, "\\", "_"))
	if fname == "" || fname == "." || fname == "/" {
		fname = "download"
	}
	// Always serve as an opaque download: never render backed-up content in the app's origin.
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": fname}))
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size(), 10))
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if _, err := io.CopyN(w, rd, f.Size()); err != nil {
		panic(http.ErrAbortHandler)
	}
}
