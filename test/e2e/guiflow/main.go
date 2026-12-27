// Command guiflow drives the blobfish web interface over HTTP like a browser would
// (cookies, CSRF tokens, redirects) and walks through the complete user journey:
// setup → login → S3 connection → buckets → repository → job → backup → browse →
// restore into another bucket → verification. It exits non-zero on the first failure.
//
// Env: BF_URL (default http://localhost:8080), BF_TOKEN (setup token, empty if already set up),
// BF_USER, BF_PASSWORD, S3_ENDPOINT (as seen from the blobfish container).
package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	base   = env("BF_URL", "https://blobfish:8443")
	client *http.Client
	csrfRe = regexp.MustCompile(`name="_csrf" value="([^"]+)"`)
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+format+"\n", a...)
	os.Exit(1)
}

func step(s string) { fmt.Println("✔", s) }

func get(path string) (string, string) {
	resp, err := client.Get(base + path)
	if err != nil {
		fail("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		fail("GET %s: status %d: %s", path, resp.StatusCode, b)
	}
	return string(b), resp.Request.URL.Path + "?" + resp.Request.URL.RawQuery
}

func csrf(html string) string {
	m := csrfRe.FindStringSubmatch(html)
	if m == nil {
		fail("no csrf token found")
	}
	return m[1]
}

func post(path string, form url.Values, token string) (string, string) {
	form.Set("_csrf", token)
	resp, err := client.PostForm(base+path, form)
	if err != nil {
		fail("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		fail("POST %s: status %d: %s", path, resp.StatusCode, b)
	}
	return string(b), resp.Request.URL.Path
}

func must(html, substr, what string) {
	if !strings.Contains(html, substr) {
		i := strings.Index(html, "<main")
		if i < 0 {
			i = 0
		}
		fail("%s: expected %q in page:\n%s", what, substr, html[i:min(len(html), i+3000)])
	}
}

func idFrom(path, prefix string) string {
	return strings.TrimPrefix(strings.SplitN(strings.TrimPrefix(path, prefix), "/", 2)[0], "/")
}

func waitRun(runPath string) string {
	for i := 0; i < 300; i++ {
		h, _ := get(runPath)
		if !strings.Contains(h, "data-poll=") {
			return h
		}
		time.Sleep(time.Second)
	}
	fail("run %s did not finish", runPath)
	return ""
}

func main() {
	jar, _ := cookiejar.New(nil)
	// The test instance uses blobfish's self-signed certificate; we pin nothing here because
	// this is a throw-away local test environment.
	client = &http.Client{Jar: jar, Timeout: 5 * time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // local test only
	user, pw := env("BF_USER", "admin"), os.Getenv("BF_PASSWORD")
	s3ep := env("S3_ENDPOINT", "http://s3:8333")

	h, p := get("/")
	if strings.HasPrefix(p, "/setup") {
		h, _ = post("/setup", url.Values{"token": {os.Getenv("BF_TOKEN")}, "username": {user}, "password": {pw}, "password2": {pw}}, csrf(h))
		must(h, "Übersicht", "setup")
		step("Ersteinrichtung")
	} else {
		h, _ = post("/login", url.Values{"username": {user}, "password": {pw}}, csrf(h))
		must(h, "Übersicht", "login")
		step("Login")
	}
	tok := csrf(h)

	// CSRF protection: a state-changing POST without/with a wrong token must be rejected.
	for _, bad := range []string{"", "wrong-token"} {
		f := url.Values{"name": {"evil"}, "_csrf": {bad}}
		resp, err := client.PostForm(base+"/connections", f)
		if err != nil || resp.StatusCode != http.StatusForbidden {
			fail("POST with CSRF token %q was not rejected (status %v)", bad, resp.StatusCode)
		}
		resp.Body.Close()
	}
	step("CSRF-Schutz greift")

	// A stranger who knows the username is throttled but must not lock out this browser.
	mine := client
	strangerJar, _ := cookiejar.New(nil)
	client = &http.Client{Jar: strangerJar, Timeout: time.Minute, Transport: mine.Transport}
	for range 6 {
		h, _ = get("/login")
		h, _ = post("/login", url.Values{"username": {user}, "password": {"falsches-passwort"}}, csrf(h))
	}
	h, _ = post("/login", url.Values{"username": {user}, "password": {pw}}, csrf(h))
	must(h, "Zu viele Fehlversuche", "throttling of unknown browsers")
	client = mine
	h, _ = post("/logout", url.Values{}, tok)
	h, _ = post("/login", url.Values{"username": {user}, "password": {pw}}, csrf(h))
	must(h, "Übersicht", "login of a known browser during an attack")
	tok = csrf(h)
	step("Fremde Fehlversuche sperren den bekannten Browser nicht aus")

	// S3 connection
	h, p = post("/connections", url.Values{"name": {"seaweed"}, "endpoint": {s3ep}, "region": {"us-east-1"},
		"access_key": {"blobfishtestkey"}, "secret_key": {"blobfish-test-secret-not-for-production"}, "path_style": {"on"}}, tok)
	connID := idFrom(p, "/connections/")
	must(h, "Verbindung gespeichert", "connection save")
	if strings.Contains(h, "blobfish-test-secret-not-for-production") {
		fail("secret key echoed back in HTML")
	}
	step("S3-Verbindung angelegt (Secret wird nicht zurückgegeben)")
	h, _ = post("/connections/"+connID+"/test", url.Values{}, tok)
	must(h, "Verbindung erfolgreich", "connection test")
	must(h, "produktion", "bucket discovery")
	step("Verbindungstest & Bucket-Erkennung")
	post("/connections/"+connID+"/buckets", url.Values{"bucket": {"produktion"}, "use_source": {"on"}}, tok)
	h, _ = post("/connections/"+connID+"/buckets", url.Values{"bucket": {"restore-ziel"}, "use_target": {"on"}}, tok)
	must(h, "restore-ziel", "bucket add")
	step("Buckets registriert (Quelle / Restore-Ziel)")

	// repository (local, inside the container volume)
	h, p = post("/repositories", url.Values{"name": {"lokal"}, "action": {"create"}, "kind": {"local"}, "local_path": {"/repos"},
		"subdir": {"blobfish-repo"}, "verify_schedule": {"0 3 * * 0"}, "verify_percent": {"10"}, "maintenance_schedule": {"30 2 * * *"}}, tok)
	must(h, "Recovery-Kit sichern", "repository create")
	repoID := idFrom(p, "/repositories/")
	step("Repository angelegt, Recovery-Kit wird eingefordert")
	// kit requires re-authentication
	h, _ = post("/repositories/"+repoID+"/kit", url.Values{"current": {"falsch"}}, tok)
	must(h, "Aktuelles Passwort falsch", "kit without password")
	form := url.Values{"current": {pw}, "_csrf": {tok}}
	kr, err := client.PostForm(base+"/repositories/"+repoID+"/kit", form)
	if err != nil {
		fail("kit: %v", err)
	}
	kit, _ := io.ReadAll(kr.Body)
	kr.Body.Close()
	if !strings.Contains(string(kit), "Repository-Passwort:") || !strings.Contains(kr.Header.Get("Content-Disposition"), "attachment") {
		fail("recovery kit download broken")
	}
	post("/repositories/"+repoID+"/kit/confirm", url.Values{}, tok)
	step("Recovery-Kit nur nach Re-Authentifizierung, Bestätigung gesetzt")

	// job
	h, _ = get("/jobs/new")
	bucketID := regexp.MustCompile(`<option value="(\d+)"[^>]*>seaweed: produktion`).FindStringSubmatch(h)
	if bucketID == nil {
		fail("source bucket not offered in job form")
	}
	if strings.Contains(h, "seaweed: restore-ziel") {
		fail("target-only bucket offered as backup source")
	}
	h, p = post("/jobs", url.Values{"name": {"produktion-nightly"}, "bucket_id": {bucketID[1]}, "repository_id": {repoID}, "schedule": {"0 1 * * *"},
		"enabled": {"on"}, "keep_latest": {"5"}, "keep_daily": {"7"}, "compression": {"zstd"}, "parallelism": {"8"}, "excludes": {"**/*.tmp"}}, tok)
	must(h, "Job gespeichert", "job save")
	must(h, "Nächster Lauf", "next run computed")
	jobID := idFrom(p, "/jobs/")
	step("Backup-Job mit Zeitplan & Retention angelegt")

	// clone: prefilled form, nothing stored until it is submitted
	h, _ = get("/jobs/" + jobID + "/clone")
	must(h, `value="produktion-nightly (Kopie)"`, "clone name")
	must(h, `action="/jobs"`, "clone creates a new job")
	must(h, "**/*.tmp", "clone takes over the settings")
	if h, _ = get("/jobs"); strings.Contains(h, "(Kopie)") {
		fail("opening the clone form must not store a job")
	}
	h, p = post("/jobs", url.Values{"name": {"produktion-nightly (Kopie)"}, "bucket_id": {bucketID[1]}, "repository_id": {repoID}, "schedule": {""},
		"keep_latest": {"5"}, "compression": {"zstd"}, "parallelism": {"8"}}, tok)
	must(h, "Job gespeichert", "clone save")
	cloneID := idFrom(p, "/jobs/")
	if cloneID == jobID {
		fail("clone overwrote the original job")
	}
	h, _ = get("/jobs")
	must(h, "5 letzte", "retention in job list")
	must(h, "(Kopie)", "clone in job list")
	h, _ = post("/jobs/"+cloneID+"/delete", url.Values{}, tok)
	must(h, "Job gelöscht", "clone delete")
	step("Job geklont, Original unverändert")

	// run backup twice
	_, runPath := post("/jobs/"+jobID+"/run", url.Values{}, tok)
	h = waitRun(runPath)
	must(h, "erfolgreich", "backup 1")
	must(h, "Gesichert / gelistet", "backup stats")
	step("Backup 1 erfolgreich")
	_, runPath = post("/jobs/"+jobID+"/run", url.Values{}, tok)
	h = waitRun(runPath)
	must(h, "erfolgreich", "backup 2")
	if !regexp.MustCompile(`S3-Requests \(LIST/HEAD/GET\)</span><strong>\d+ / 0 / 0</strong>`).MatchString(h) {
		fail("incremental backup issued HEAD/GET requests")
	}
	step("Backup 2 inkrementell: keine Objekt-Downloads, keine HEAD-Requests")

	// tighten retention to 1 snapshot, preview, then apply
	h, _ = post("/jobs/"+jobID, url.Values{"name": {"produktion-nightly"}, "bucket_id": {bucketID[1]}, "repository_id": {repoID}, "schedule": {"0 1 * * *"},
		"enabled": {"on"}, "keep_latest": {"1"}, "compression": {"zstd"}, "parallelism": {"8"}, "excludes": {"**/*.tmp"}}, tok)
	must(h, "Job gespeichert", "job update retention")
	h, _ = post("/jobs/"+jobID+"/retention", url.Values{"dry_run": {"1"}}, tok)
	must(h, "Vorschau: 0 Snapshot(s) würden", "retention preview")
	must(h, "1 weitere(r) bleibt/bleiben wegen der Schutzfrist (14 Tage)", "protection in preview")
	h, _ = post("/jobs/"+jobID+"/retention", url.Values{}, tok)
	must(h, "aktuelle Passwort angeben", "retention apply needs password")
	h, _ = post("/jobs/"+jobID+"/retention", url.Values{"current": {pw}}, tok)
	must(h, "0 Snapshot(s) entfernt. 1 weitere(r)", "retention apply honours protection")
	step("Aufbewahrung: Vorschau, Passwortpflicht, Schutzfrist schützt junge Snapshots")

	// browse
	h, _ = get("/snapshots/" + repoID)
	m := regexp.MustCompile(`/snapshots/\d+/s/([0-9a-f]+)`).FindStringSubmatch(h)
	if m == nil {
		fail("no snapshot listed")
	}
	snap := m[1]
	h, _ = get("/snapshots/" + repoID + "/s/" + snap)
	must(h, "rechnungen/", "browse root")
	if strings.Contains(h, "<script>alert") {
		fail("XSS: object name rendered unescaped")
	}
	must(h, "&lt;script&gt;alert(1)&lt;/", "escaped hostile key")
	step("Snapshot durchsuchbar, feindliche Objektnamen werden escaped")
	h, _ = get("/snapshots/" + repoID + "/s/" + snap + "?path=rechnungen/2026")
	must(h, `class="ico"`, "browse subfolder")

	// download of hostile html file is served as opaque attachment
	fr, err := client.Get(base + "/snapshots/" + repoID + "/s/" + snap + "/file?path=" + url.QueryEscape("<script>alert(1)<") + "%2Fscript>.html")
	if err == nil {
		if fr.StatusCode == 200 && fr.Header.Get("Content-Type") != "application/octet-stream" {
			fail("download not served as octet-stream")
		}
		fr.Body.Close()
	}

	// restore folder rechnungen/2026 into restore-ziel
	h, _ = post("/snapshots/"+repoID+"/s/"+snap+"/restore", url.Values{"path": {"rechnungen"}, "item": {"2026"}}, tok)
	must(h, "Wiederherstellen", "restore form")
	tb := regexp.MustCompile(`<option value="(\d+)"[^>]*>seaweed: restore-ziel`).FindStringSubmatch(h)
	if tb == nil {
		fail("target bucket not offered")
	}
	if strings.Contains(h, ">seaweed: produktion") {
		fail("source-only bucket offered as restore target")
	}
	_, runPath = post("/snapshots/"+repoID+"/s/"+snap+"/restore/start", url.Values{"path": {"rechnungen"}, "item": {"2026"}, "target_bucket": {tb[1]},
		"target_prefix": {"wiederhergestellt/rechnungen/"}, "conflict": {"skip"}, "verify": {"on"}, "parallelism": {"8"}}, tok)
	h = waitRun(runPath)
	must(h, "erfolgreich", "restore")
	must(h, "<span>Nach Upload verifiziert</span><strong>25</strong>", "25 verified objects")
	step("Ordner-Restore in anderen Bucket: 25 Objekte hochgeladen und per SHA-256 verifiziert")
	// dry run against the same target: everything exists already
	_, runPath = post("/snapshots/"+repoID+"/s/"+snap+"/restore/start", url.Values{"path": {"rechnungen"}, "item": {"2026"}, "target_bucket": {tb[1]},
		"target_prefix": {"wiederhergestellt/rechnungen/"}, "conflict": {"skip"}, "dry_run": {"on"}}, tok)
	h = waitRun(runPath)
	must(h, "Probelauf", "dry run")
	must(h, "<span>Übersprungen</span><strong>25</strong>", "dry run detects existing objects")
	step("Probelauf erkennt vorhandene Objekte, schreibt nichts")

	// verification
	_, runPath = post("/repositories/"+repoID+"/verify", url.Values{"percent": {"100"}}, tok)
	h = waitRun(runPath)
	must(h, "erfolgreich", "verify")
	must(h, "<span>Fehler</span><strong>0</strong>", "verify without errors")
	step("Verifikation (100 % gelesen) ohne Fehler")

	_, runPath = post("/repositories/"+repoID+"/maintenance", url.Values{"mode": {"full"}}, tok)
	h = waitRun(runPath)
	must(h, "erfolgreich", "maintenance")
	step("Full-Maintenance erfolgreich")

	time.Sleep(2 * time.Second)
	h, _ = get("/repositories/" + repoID)
	must(h, "Ersparnis durch Dedup + Kompression", "stats")
	h, _ = get("/settings")
	must(h, "recovery_kit_downloaded", "audit log")
	step("Statistik & Audit-Log vorhanden")
	if nfs := os.Getenv("BF_NFS_SERVER"); nfs != "" {
		// invalid mount options are rejected before anything is mounted
		h, _ = post("/repositories", url.Values{"name": {"nfs-evil"}, "action": {"create"}, "kind": {"nfs"}, "nfs_server": {nfs}, "nfs_export": {"/"},
			"nfs_version": {"4.2"}, "nfs_options": {"exec,suid"}, "subdir": {"repo"}}, tok)
		must(h, "nicht erlaubt", "unsafe NFS options rejected")
		step("Unsichere NFS-Mount-Optionen (exec,suid) werden abgelehnt")

		h, p = post("/repositories", url.Values{"name": {"nfs-nas"}, "action": {"create"}, "kind": {"nfs"}, "nfs_server": {nfs}, "nfs_export": {"/"},
			"nfs_version": {"4.2"}, "nfs_options": {"rsize=1048576,wsize=1048576"}, "subdir": {"blobfish-repo"},
			"verify_schedule": {"0 3 * * 0"}, "verify_percent": {"5"}, "maintenance_schedule": {"30 2 * * *"}}, tok)
		must(h, "eingebunden", "nfs repository create")
		nfsRepo := idFrom(p, "/repositories/")
		step("NFS-Repository über die GUI eingebunden und initialisiert")
		h, p = post("/jobs", url.Values{"name": {"produktion-nfs"}, "bucket_id": {bucketID[1]}, "repository_id": {nfsRepo}, "schedule": {""},
			"enabled": {"on"}, "keep_latest": {"3"}, "compression": {"zstd"}, "parallelism": {"8"}}, tok)
		must(h, "Job gespeichert", "nfs job")
		_, runPath = post("/jobs/"+idFrom(p, "/jobs/")+"/run", url.Values{}, tok)
		h = waitRun(runPath)
		must(h, "erfolgreich", "nfs backup")
		step("Backup auf NFS erfolgreich")
		h, _ = get("/snapshots/" + nfsRepo)
		m = regexp.MustCompile(`/snapshots/\d+/s/([0-9a-f]+)`).FindStringSubmatch(h)
		if m == nil {
			fail("no snapshot on nfs repo")
		}
		h, _ = post("/snapshots/"+nfsRepo+"/s/"+m[1]+"/restore/start", url.Values{"path": {""}, "item": {"bilder"}, "target_bucket": {tb[1]},
			"target_prefix": {"aus-nfs/"}, "conflict": {"overwrite"}, "verify": {"on"}}, tok)
		must(h, "aktuelle Passwort angeben", "overwrite restore needs password")
		step("Überschreibender Restore verlangt das Passwort")
		_, runPath = post("/snapshots/"+nfsRepo+"/s/"+m[1]+"/restore/start", url.Values{"path": {""}, "item": {"bilder"}, "target_bucket": {tb[1]},
			"target_prefix": {"aus-nfs/"}, "conflict": {"overwrite"}, "verify": {"on"}, "current": {pw}}, tok)
		h = waitRun(runPath)
		must(h, "<span>Nach Upload verifiziert</span><strong>2</strong>", "nfs restore verified")
		step("Restore aus NFS-Repository verifiziert")
		_, runPath = post("/repositories/"+nfsRepo+"/verify", url.Values{"percent": {"100"}}, tok)
		h = waitRun(runPath)
		must(h, "<span>Fehler</span><strong>0</strong>", "nfs verify")
		step("Verifikation des NFS-Repositories ohne Fehler")
	}
	// configuration backup into the repository
	h, _ = get("/repositories/" + repoID)
	if regexp.MustCompile(`Letzte Konfigurationssicherung</span><span class="small">–`).MatchString(h) {
		fail("no configuration backup recorded in repository stats")
	}
	step("Konfiguration von blobfish im Repository gesichert")

	// notifications via webhook (receiver runs inside this test container)
	got := make(chan map[string]any, 10)
	go func() {
		_ = http.ListenAndServe(":8099", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			got <- m
		}))
	}()
	hookURL := "http://" + ownIP() + ":8099/hook"
	h, _ = post("/settings/notify", url.Values{"webhook": {hookURL}, "on_warning": {"on"}, "on_success": {"on"}}, tok)
	must(h, "Aktuelles Passwort falsch", "notify settings need password")
	h, _ = post("/settings/notify", url.Values{"webhook": {hookURL}, "on_warning": {"on"}, "on_success": {"on"}, "current": {pw}}, tok)
	must(h, "Benachrichtigungen gespeichert", "notify save")
	if strings.Contains(h, hookURL) {
		fail("webhook URL echoed back in HTML")
	}
	h, _ = post("/settings/notify/test", url.Values{}, tok)
	must(h, "Testnachricht gesendet", "notify test")
	expectEvent(got, "Testnachricht")
	_, runPath = post("/jobs/"+jobID+"/run", url.Values{}, tok)
	waitRun(runPath)
	expectEvent(got, "erfolgreich")
	step("Benachrichtigung per Webhook: Testnachricht und Lauf-Ergebnis empfangen")

	resp, err := client.Get(base + "/healthz/backups")
	if err != nil {
		fail("healthz/backups: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(body), "errors=") || (resp.StatusCode != 200 && resp.StatusCode != 503) {
		fail("healthz/backups: %d %q", resp.StatusCode, body)
	}
	step("Monitoring-Endpoint /healthz/backups antwortet (" + strings.TrimSpace(string(body)) + ")")

	fmt.Println("\nALLE GUI-SCHRITTE ERFOLGREICH")
}

func ownIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	fail("no IP address found")
	return ""
}

func expectEvent(ch chan map[string]any, substr string) {
	deadline := time.After(30 * time.Second)
	for {
		select {
		case m := <-ch:
			if t, _ := m["text"].(string); strings.Contains(t, substr) {
				return
			}
		case <-deadline:
			fail("no webhook event containing %q received", substr)
		}
	}
}
