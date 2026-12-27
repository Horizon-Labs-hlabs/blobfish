// Package web implements the blobfish web interface.
package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kopia/kopia/snapshot"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/app"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/auth"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/engine"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
	webassets "github.com/Horizon-Labs-hlabs/blobfish/web"
)

const (
	sessionCookie = "__Host-blobfish_session"
	preCookie     = "__Host-blobfish_pre"
	maxFormBytes  = 1 << 20
)

// Server is the HTTP handler.
type Server struct {
	A            *app.App
	Log          *slog.Logger
	pages        map[string]*template.Template
	throttle     *auth.Throttle
	deviceMu     sync.Mutex
	deviceSecret []byte // HMAC key for device cookies, loaded on first use
	static       http.Handler

	flashMu sync.Mutex
	flashes map[string][]Flash
}

// Flash is a one-time message.
type Flash struct {
	Kind string // ok | error | warn
	Msg  string
}

type ctxKey int

const (
	ctxSession ctxKey = iota
	ctxUser
)

// New creates the web server.
func New(a *app.App, log *slog.Logger) (*Server, error) {
	s := &Server{A: a, Log: log, throttle: auth.NewThrottle(), flashes: map[string][]Flash{}}
	trustProxy = a.Cfg.BehindProxy
	if err := s.loadTemplates(); err != nil {
		return nil, err
	}
	st, err := fs.Sub(webassets.FS, "static")
	if err != nil {
		return nil, err
	}
	s.static = http.StripPrefix("/static/", http.FileServer(http.FS(st)))
	return s, nil
}

var funcs = template.FuncMap{
	"bytes": engine.HumanBytes,
	"time": func(t any) string {
		switch v := t.(type) {
		case time.Time:
			if v.IsZero() {
				return "–"
			}
			return v.Local().Format("02.01.2006 15:04:05")
		case *time.Time:
			if v == nil || v.IsZero() {
				return "–"
			}
			return v.Local().Format("02.01.2006 15:04:05")
		}
		return "–"
	},
	"timeShort": func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return "–"
		}
		return t.Local().Format("02.01.2006 15:04")
	},
	"retention": retentionParts,
	"dur":       func(d time.Duration) string { return d.String() },
	"secs":      func(n int64) string { return (time.Duration(n) * time.Second).String() },
	"statusClass": func(s string) string {
		switch s {
		case store.RunSuccess:
			return "ok"
		case store.RunWarning:
			return "warn"
		case store.RunFailed:
			return "err"
		case store.RunRunning, store.RunQueued:
			return "run"
		}
		return "muted"
	},
	"statusText": func(s string) string {
		return map[string]string{store.RunSuccess: "erfolgreich", store.RunWarning: "mit Warnungen", store.RunFailed: "fehlgeschlagen",
			store.RunRunning: "läuft", store.RunQueued: "wartet", store.RunCanceled: "abgebrochen"}[s]
	},
	"kindText": func(s string) string {
		return map[string]string{store.KindBackup: "Backup", store.KindRestore: "Restore", store.KindVerify: "Verifikation", store.KindMaintenance: "Maintenance"}[s]
	},
	"pct": func(a, b int64) int64 {
		if b <= 0 {
			return 0
		}
		p := a * 100 / b
		if p > 100 {
			p = 100
		}
		return p
	},
	"ratio": func(f float64) string { return fmt.Sprintf("%.2f×", f) },
	"join":  strings.Join,
	"list":  func(xs ...string) []string { return xs },
	"add":   func(a, b int) int { return a + b },
	"pathJoin": func(base, name string) string {
		if base == "" {
			return name
		}
		return base + "/" + name
	},
	// srcq renders the (already URL-encoded) query identifying a snapshot source.
	"srcq": func(si snapshot.SourceInfo) template.URL { return template.URL(sourceQuery(si)) }, //nolint:gosec // built by url.Values.Encode
	"deref": func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	},
}

func (s *Server) loadTemplates() error {
	s.pages = map[string]*template.Template{}
	entries, err := fs.Glob(webassets.FS, "templates/*.html")
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := path.Base(e)
		if name == "base.html" || name == "partials.html" {
			continue
		}
		t, err := template.New("base.html").Funcs(funcs).ParseFS(webassets.FS, "templates/base.html", "templates/partials.html", e)
		if err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		s.pages[strings.TrimSuffix(name, ".html")] = t
	}
	return nil
}

// Page is the common template data.
type Page struct {
	Title   string
	Nav     string
	User    *store.User
	CSRF    string
	Flash   []Flash
	Locked  bool
	KeyMode string
	Data    any
	Errors  map[string]string
	Form    url.Values
	Version string
	Bare    bool // no navigation (login/setup)
}

// Version is set by main.
var Version = "dev"

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, p *Page) {
	t := s.pages[name]
	if t == nil {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	if se := sessionFrom(r); se != nil {
		p.CSRF = se.CSRF
		p.Flash = s.takeFlash(se.IDHash)
	}
	if p.CSRF == "" {
		p.CSRF = preToken(r)
	}
	if u := userFrom(r); u != nil {
		p.User = u
	}
	p.Locked = s.A.Locked()
	p.KeyMode = string(s.A.Cfg.KeyMode)
	p.Version = Version
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "base.html", p); err != nil {
		s.Log.Error("render", "template", name, "err", err)
	}
}

func (s *Server) renderFragment(w http.ResponseWriter, name, block string, data any) {
	t := s.pages[name]
	if t == nil {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, block, data); err != nil {
		s.Log.Error("render fragment", "template", name, "err", err)
	}
}

func (s *Server) flash(r *http.Request, kind, msg string) {
	se := sessionFrom(r)
	if se == nil {
		return
	}
	s.flashMu.Lock()
	defer s.flashMu.Unlock()
	if len(s.flashes[se.IDHash]) < 10 {
		s.flashes[se.IDHash] = append(s.flashes[se.IDHash], Flash{kind, msg})
	}
}

func (s *Server) takeFlash(id string) []Flash {
	s.flashMu.Lock()
	defer s.flashMu.Unlock()
	f := s.flashes[id]
	delete(s.flashes, id)
	return f
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request, to string) {
	if !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || strings.HasPrefix(to, "/\\") {
		to = "/" // only paths of this application, never another site
	}
	http.Redirect(w, r, to, http.StatusSeeOther) //nolint:gosec // local paths only, see above
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error, back string) {
	s.flash(r, "error", err.Error())
	s.redirect(w, r, back)
}

func (s *Server) audit(r *http.Request, action, detail string) {
	user := ""
	if u := userFrom(r); u != nil {
		user = u.Username
	}
	s.A.Store.Audit(r.Context(), user, clientIP(r), action, detail)
	s.Log.Info("audit", "user", user, "ip", clientIP(r), "action", action, "detail", detail)
}

func (s *Server) healthBackups(w http.ResponseWriter, r *http.Request) {
	ps, err := s.A.Health(r.Context(), time.Now())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("error\n"))
		return
	}
	errs, warns := 0, 0
	for _, p := range ps {
		if p.Severity == "error" {
			errs++
		} else if !strings.HasPrefix(p.Key, "kit-") && p.Key != "masterkey" {
			warns++
		}
	}
	if errs+warns > 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_, _ = fmt.Fprintf(w, "errors=%d warnings=%d\n", errs, warns)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("ungültige ID")
	}
	return id, nil
}

func formInt(r *http.Request, name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(r.FormValue(name))); err == nil {
		return v
	}
	return def
}

func formBool(r *http.Request, name string) bool {
	v := r.FormValue(name)
	return v == "on" || v == "1" || v == "true"
}

func sessionFrom(r *http.Request) *store.Session {
	se, _ := r.Context().Value(ctxSession).(*store.Session)
	return se
}

func userFrom(r *http.Request) *store.User {
	u, _ := r.Context().Value(ctxUser).(*store.User)
	return u
}

// trustProxy is set when blobfish runs behind a TLS-terminating reverse proxy.
var trustProxy bool

// clientIP returns the client address. Behind a trusted reverse proxy the right-most
// X-Forwarded-For entry is used: it was appended by our own proxy and cannot be spoofed
// by the client (left-most entries can).
func clientIP(r *http.Request) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func preToken(r *http.Request) string {
	if c, err := r.Cookie(preCookie); err == nil && len(c.Value) >= 40 {
		return c.Value
	}
	return ""
}

// Routes returns the full handler including middleware.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	// Monitoring endpoint (e.g. Uptime Kuma): 200 if all backups are healthy, 503 otherwise.
	// Returns only counts, no details.
	mux.HandleFunc("GET /healthz/backups", s.healthBackups)
	mux.Handle("GET /static/", s.static)

	mux.HandleFunc("GET /setup", s.setupForm)
	mux.HandleFunc("POST /setup", s.setupSubmit)
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /login/totp", s.totpForm)
	mux.HandleFunc("POST /login/totp", s.totpSubmit)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /unlock", s.unlockForm)
	mux.HandleFunc("POST /unlock", s.unlockSubmit)

	mux.HandleFunc("GET /{$}", s.dashboard)

	mux.HandleFunc("GET /connections", s.connList)
	mux.HandleFunc("GET /connections/new", s.connNew)
	mux.HandleFunc("POST /connections", s.connSave)
	mux.HandleFunc("GET /connections/{id}", s.connEdit)
	mux.HandleFunc("POST /connections/{id}", s.connSave)
	mux.HandleFunc("POST /connections/{id}/delete", s.connDelete)
	mux.HandleFunc("POST /connections/{id}/test", s.connTest)
	mux.HandleFunc("POST /connections/{id}/buckets", s.bucketAdd)
	mux.HandleFunc("POST /buckets/{id}", s.bucketUpdate)
	mux.HandleFunc("POST /buckets/{id}/delete", s.bucketDelete)

	mux.HandleFunc("GET /repositories", s.repoList)
	mux.HandleFunc("GET /repositories/new", s.repoNew)
	mux.HandleFunc("POST /repositories", s.repoCreate)
	mux.HandleFunc("GET /repositories/{id}", s.repoShow)
	mux.HandleFunc("POST /repositories/{id}", s.repoUpdate)
	mux.HandleFunc("POST /repositories/{id}/kit", s.repoKit)
	mux.HandleFunc("POST /repositories/{id}/kit/confirm", s.repoKitConfirm)
	mux.HandleFunc("POST /repositories/{id}/verify", s.repoVerify)
	mux.HandleFunc("POST /repositories/{id}/maintenance", s.repoMaintenance)
	mux.HandleFunc("POST /repositories/{id}/stats", s.repoStats)
	mux.HandleFunc("POST /repositories/{id}/mount", s.repoMount)
	mux.HandleFunc("POST /repositories/{id}/unmount", s.repoUnmount)
	mux.HandleFunc("POST /repositories/{id}/delete", s.repoDelete)

	mux.HandleFunc("GET /jobs", s.jobList)
	mux.HandleFunc("GET /jobs/new", s.jobNew)
	mux.HandleFunc("POST /jobs", s.jobSave)
	mux.HandleFunc("GET /jobs/{id}", s.jobEdit)
	mux.HandleFunc("GET /jobs/{id}/clone", s.jobClone)
	mux.HandleFunc("POST /jobs/{id}", s.jobSave)
	mux.HandleFunc("POST /jobs/{id}/run", s.jobRun)
	mux.HandleFunc("POST /jobs/{id}/delete", s.jobDelete)
	mux.HandleFunc("POST /jobs/{id}/retention", s.jobRetention)
	mux.HandleFunc("POST /jobs/{id}/accept-shrink", s.jobAcceptShrink)

	mux.HandleFunc("GET /runs", s.runList)
	mux.HandleFunc("GET /runs/{id}", s.runShow)
	mux.HandleFunc("GET /runs/{id}/live", s.runLive)
	mux.HandleFunc("POST /runs/{id}/cancel", s.runCancel)
	mux.HandleFunc("POST /runs/{id}/retry", s.runRetry)

	mux.HandleFunc("GET /snapshots", s.snapRepos)
	mux.HandleFunc("GET /snapshots/{repo}", s.snapSources)
	mux.HandleFunc("GET /snapshots/{repo}/source", s.snapList)
	mux.HandleFunc("GET /snapshots/{repo}/s/{snap}", s.snapBrowse)
	mux.HandleFunc("POST /snapshots/{repo}/s/{snap}/restore", s.restoreForm)
	mux.HandleFunc("POST /snapshots/{repo}/s/{snap}/restore/start", s.restoreStart)
	mux.HandleFunc("POST /snapshots/{repo}/s/{snap}/download", s.downloadTar)
	mux.HandleFunc("GET /snapshots/{repo}/s/{snap}/file", s.downloadFile)

	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("POST /settings/password", s.settingsPassword)
	mux.HandleFunc("POST /settings/totp/start", s.totpStart)
	mux.HandleFunc("POST /settings/totp/enable", s.totpEnable)
	mux.HandleFunc("POST /settings/totp/disable", s.totpDisable)
	mux.HandleFunc("POST /settings/notify", s.settingsNotify)
	mux.HandleFunc("POST /settings/notify/test", s.settingsNotifyTest)
	mux.HandleFunc("POST /settings/masterkey", s.settingsMasterKey)

	return s.withRecover(s.withSecurityHeaders(s.withSession(s.withAccessControl(s.withCSRF(mux)))))
}

// ---------- middleware ----------

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				s.Log.Error("panic", "path", r.URL.Path, "err", p)
				http.Error(w, "interner Fehler", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		h.Set("Strict-Transport-Security", "max-age=63072000")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") || strings.HasPrefix(r.URL.Path, "/healthz") {
			next.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" && len(c.Value) < 100 {
			ctx := r.Context()
			idHash := auth.HashToken(c.Value)
			se, err := s.A.Store.GetSession(ctx, idHash)
			now := time.Now()
			if err == nil && now.Sub(se.LastSeen) < s.A.Cfg.SessionIdle && now.Sub(se.CreatedAt) < s.A.Cfg.SessionMax {
				if u, err := s.A.Store.UserByID(ctx, se.UserID); err == nil {
					if now.Sub(se.LastSeen) > time.Minute {
						_ = s.A.Store.TouchSession(ctx, idHash, now)
					}
					ctx = context.WithValue(ctx, ctxSession, se)
					ctx = context.WithValue(ctx, ctxUser, u)
					r = r.WithContext(ctx)
				}
			} else if err == nil {
				_ = s.A.Store.DeleteSession(ctx, idHash)
			}
		}
		// pre-session CSRF cookie for login/setup forms
		if sessionFrom(r) == nil && preToken(r) == "" {
			tok := auth.NewToken()
			http.SetCookie(w, &http.Cookie{Name: preCookie, Value: tok, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 3600})
			r.AddCookie(&http.Cookie{Name: preCookie, Value: tok}) //nolint:gosec // request cookie, attributes only exist in responses
		}
		next.ServeHTTP(w, r)
	})
}

var publicPaths = map[string]bool{"/login": true, "/setup": true, "/healthz": true}

func (s *Server) withAccessControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/static/") || p == "/healthz" || p == "/healthz/backups" {
			next.ServeHTTP(w, r)
			return
		}
		if !s.A.SetupDone(r.Context()) {
			if p != "/setup" {
				s.redirect(w, r, "/setup")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if p == "/setup" {
			s.redirect(w, r, "/login")
			return
		}
		se := sessionFrom(r)
		if se == nil {
			if publicPaths[p] {
				next.ServeHTTP(w, r)
				return
			}
			s.redirect(w, r, "/login")
			return
		}
		if se.MFAPending {
			if p == "/login/totp" || p == "/logout" || (p == "/unlock" && s.A.Locked()) {
				next.ServeHTTP(w, r)
				return
			}
			s.redirect(w, r, "/login/totp")
			return
		}
		if p == "/login" || p == "/login/totp" {
			s.redirect(w, r, "/")
			return
		}
		if s.A.Locked() && p != "/unlock" && p != "/logout" {
			s.redirect(w, r, "/unlock")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		// Defense in depth: reject cross-site requests via Fetch Metadata / Origin.
		if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "null" {
			if u, err := url.Parse(o); err != nil || u.Host != r.Host {
				http.Error(w, "origin mismatch", http.StatusForbidden)
				return
			}
		}
		want := preToken(r)
		if se := sessionFrom(r); se != nil {
			want = se.CSRF
		}
		got := r.Header.Get("X-CSRF-Token")
		if got == "" {
			got = r.FormValue("_csrf")
		}
		if want == "" || !auth.ConstantTimeEqual(got, want) {
			http.Error(w, "CSRF-Token ungültig – bitte Seite neu laden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// startSession creates a new session (fresh ID: prevents session fixation).
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User, mfaPending bool) error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.A.Store.DeleteSession(r.Context(), auth.HashToken(c.Value))
	}
	tok := auth.NewToken()
	now := time.Now()
	ua := r.UserAgent()
	if len(ua) > 200 {
		ua = ua[:200]
	}
	se := &store.Session{IDHash: auth.HashToken(tok), UserID: u.ID, CSRF: auth.NewToken(), MFAPending: mfaPending, CreatedAt: now, LastSeen: now, IP: clientIP(r), UserAgent: ua}
	if err := s.A.Store.CreateSession(r.Context(), se); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: tok, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	return nil
}

func (s *Server) endSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.A.Store.DeleteSession(r.Context(), auth.HashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
}
