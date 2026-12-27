package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/app"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/auth"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/config"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/mount"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/notify"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/secrets"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{3,64}$`)

const minPassphraseLen = 16

func (s *Server) setupForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "setup", &Page{Title: "Ersteinrichtung", Bare: true, Form: url.Values{"username": {"admin"}}})
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	errs := map[string]string{}
	if d := s.throttle.Blocked("setup:" + ipBucket(clientIP(r))); d > 0 {
		errs["token"] = "Zu viele Versuche – bitte warten."
	}
	token := strings.TrimSpace(r.FormValue("token"))
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.A.SetupToken)) != 1 || s.A.SetupToken == "" {
		errs["token"] = "Setup-Token ungültig (siehe Container-Log)."
		s.throttle.Fail("setup:" + ipBucket(clientIP(r)))
	}
	user := strings.TrimSpace(r.FormValue("username"))
	if !usernameRe.MatchString(user) {
		errs["username"] = "3–64 Zeichen: Buchstaben, Ziffern, . _ -"
	}
	pw := r.FormValue("password")
	if err := auth.ValidatePassword(pw); err != nil {
		errs["password"] = err.Error()
	} else if pw != r.FormValue("password2") {
		errs["password2"] = "Passwörter stimmen nicht überein"
	}
	passphrase := r.FormValue("passphrase")
	if s.A.Cfg.KeyMode == config.KeyModePassphrase {
		if len([]rune(passphrase)) < minPassphraseLen {
			errs["passphrase"] = "Die Master-Passphrase muss mindestens 16 Zeichen lang sein"
		} else if passphrase != r.FormValue("passphrase2") {
			errs["passphrase2"] = "Passphrasen stimmen nicht überein"
		} else if passphrase == pw {
			errs["passphrase"] = "Master-Passphrase und Login-Passwort müssen sich unterscheiden"
		}
	}
	if len(errs) > 0 {
		form := url.Values{"username": {user}, "token": {token}}
		s.render(w, r, "setup", &Page{Title: "Ersteinrichtung", Bare: true, Errors: errs, Form: form})
		return
	}
	if s.A.Cfg.KeyMode == config.KeyModePassphrase {
		if err := s.A.UnlockWithPassphrase(ctx, passphrase); err != nil {
			s.render(w, r, "setup", &Page{Title: "Ersteinrichtung", Bare: true, Errors: map[string]string{"passphrase": err.Error()}})
			return
		}
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	id, err := s.A.Store.CreateUser(ctx, user, hash)
	if err != nil {
		s.render(w, r, "setup", &Page{Title: "Ersteinrichtung", Bare: true, Errors: map[string]string{"username": err.Error()}})
		return
	}
	_ = s.A.Store.SetMeta(ctx, app.MetaSetupDone, []byte("1"))
	s.A.SetupToken = ""
	s.A.Store.Audit(ctx, user, clientIP(r), "setup", "Ersteinrichtung abgeschlossen")
	u, _ := s.A.Store.UserByID(ctx, id)
	if err := s.startSession(w, r, u, false); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	s.rememberDevice(w, r, u)
	s.redirect(w, r, "/")
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", &Page{Title: "Anmelden", Bare: true})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := strings.TrimSpace(r.FormValue("username"))
	pw := r.FormValue("password")
	u, err := s.A.Store.UserByName(ctx, user)
	if err != nil {
		u = nil
	}
	keys := s.loginKeys(r, user, u)
	if d := s.throttle.Blocked(keys...); d > 0 {
		s.render(w, r, "login", &Page{Title: "Anmelden", Bare: true, Errors: map[string]string{"form": "Zu viele Fehlversuche. Bitte in " + d.Round(time.Second).String() + " erneut versuchen."}, Form: url.Values{"username": {user}}})
		return
	}
	hash := ""
	if u != nil {
		hash = u.PwHash
	}
	if !auth.VerifyPassword(hash, pw) || u == nil {
		s.throttle.Fail(keys...)
		s.A.Store.Audit(ctx, user, clientIP(r), "login_failed", "")
		s.render(w, r, "login", &Page{Title: "Anmelden", Bare: true, Errors: map[string]string{"form": "Benutzername oder Passwort falsch."}, Form: url.Values{"username": {user}}})
		return
	}
	mfa := len(u.TOTPSecret) > 0
	if err := s.startSession(w, r, u, mfa); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	if mfa {
		s.redirect(w, r, "/login/totp")
		return
	}
	s.throttle.Success(keys...)
	s.rememberDevice(w, r, u)
	s.A.Store.Audit(ctx, u.Username, clientIP(r), "login", "")
	s.redirect(w, r, "/")
}

func (s *Server) totpForm(w http.ResponseWriter, r *http.Request) {
	if sessionFrom(r) == nil {
		s.redirect(w, r, "/login")
		return
	}
	s.render(w, r, "totp", &Page{Title: "Zwei-Faktor-Code", Bare: true})
}

func (s *Server) totpSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	se, u := sessionFrom(r), userFrom(r)
	if se == nil || u == nil {
		s.redirect(w, r, "/login")
		return
	}
	// Own counter: only somebody who already passed the password step gets here, so failed logins
	// by strangers must not block the second step.
	key := "totp:" + strings.ToLower(u.Username)
	if d := s.throttle.Blocked(key); d > 0 {
		s.render(w, r, "totp", &Page{Title: "Zwei-Faktor-Code", Bare: true, Errors: map[string]string{"form": "Zu viele Fehlversuche. Bitte in " + d.Round(time.Second).String() + " erneut versuchen."}})
		return
	}
	ok := false
	if s.A.Locked() {
		// TOTP secrets are sealed with the KEK: unlock first (session stays MFA-pending).
		s.redirect(w, r, "/unlock")
		return
	}
	if secret, err := s.A.OpenTOTP(u); err == nil {
		if step, valid := auth.VerifyTOTP(secret, r.FormValue("code"), time.Now()); valid {
			ok, _ = s.A.Store.ConsumeTOTPStep(ctx, u.ID, step)
		}
	}
	if !ok {
		s.throttle.Fail(key)
		s.A.Store.Audit(ctx, u.Username, clientIP(r), "totp_failed", "")
		s.render(w, r, "totp", &Page{Title: "Zwei-Faktor-Code", Bare: true, Errors: map[string]string{"form": "Code ungültig."}})
		return
	}
	s.throttle.Success(append(s.loginKeys(r, u.Username, u), key)...)
	s.rememberDevice(w, r, u)
	_ = s.A.Store.CompleteMFA(ctx, se.IDHash)
	// rotate session id after MFA step
	if err := s.startSession(w, r, u, false); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	s.A.Store.Audit(ctx, u.Username, clientIP(r), "login", "mit TOTP")
	s.redirect(w, r, "/")
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if u := userFrom(r); u != nil {
		s.A.Store.Audit(r.Context(), u.Username, clientIP(r), "logout", "")
	}
	s.endSession(w, r)
	s.redirect(w, r, "/login")
}

func (s *Server) unlockForm(w http.ResponseWriter, r *http.Request) {
	if !s.A.Locked() {
		s.redirect(w, r, "/")
		return
	}
	s.render(w, r, "unlock", &Page{Title: "Entsperren", Bare: true, Data: map[string]any{"KeyError": s.A.KeyError}})
}

func (s *Server) unlockSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.A.Locked() {
		s.redirect(w, r, "/")
		return
	}
	if s.A.Cfg.KeyMode != config.KeyModePassphrase {
		s.render(w, r, "unlock", &Page{Title: "Entsperren", Bare: true, Errors: map[string]string{"form": "Key-Datei-Modus: Bitte Key-Datei bereitstellen und Container neu starten."}})
		return
	}
	key := "unlock:" + ipBucket(clientIP(r))
	if d := s.throttle.Blocked(key); d > 0 {
		s.render(w, r, "unlock", &Page{Title: "Entsperren", Bare: true, Errors: map[string]string{"form": "Zu viele Fehlversuche. Bitte in " + d.Round(time.Second).String() + " erneut versuchen."}})
		return
	}
	if err := s.A.UnlockWithPassphrase(ctx, r.FormValue("passphrase")); err != nil {
		s.throttle.Fail(key)
		msg := "Passphrase falsch."
		if !errors.Is(err, secrets.ErrWrongKey) {
			msg = err.Error()
		}
		s.audit(r, "unlock_failed", "")
		s.render(w, r, "unlock", &Page{Title: "Entsperren", Bare: true, Errors: map[string]string{"form": msg}})
		return
	}
	s.throttle.Success(key)
	s.audit(r, "unlock", "")
	if se := sessionFrom(r); se != nil && se.MFAPending {
		s.redirect(w, r, "/login/totp")
		return
	}
	s.redirect(w, r, "/")
}

// ---------- settings ----------

type settingsData struct {
	Notify       notify.Settings
	HasWebhook   bool
	HasSMTPPass  bool
	KeyConfirmed bool
	TOTPEnabled  bool
	TOTPSecret   string
	TOTPURI      string
	Audit        []store.AuditEntry
	MountdOK     bool
	KernelNFS    bool
	Cfg          *config.Config
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, d *settingsData, errs map[string]string) {
	u := userFrom(r)
	d.TOTPEnabled = len(u.TOTPSecret) > 0
	d.Audit, _ = s.A.Store.ListAudit(r.Context(), 100)
	d.MountdOK = s.A.Mounter.Available()
	d.KernelNFS = mount.KernelNFS4()
	d.Cfg = s.A.Cfg
	if ns, sec, err := s.A.NotifyConfig(r.Context()); err == nil {
		d.Notify, d.HasWebhook, d.HasSMTPPass = ns, sec.WebhookURL != "", sec.SMTPPassword != ""
	}
	if d.Notify.SMTPPort == 0 {
		d.Notify.SMTPPort, d.Notify.SMTPTLS = 587, "starttls"
	}
	v, _ := s.A.Store.GetMeta(r.Context(), app.MetaMasterKeySaved)
	d.KeyConfirmed = string(v) == "1"
	s.render(w, r, "settings", &Page{Title: "Einstellungen", Nav: "settings", Data: d, Errors: errs})
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	s.settingsPage(w, r, &settingsData{}, nil)
}

func (s *Server) reauth(r *http.Request) bool {
	u := userFrom(r)
	key := "reauth:" + u.Username
	if s.throttle.Blocked(key) > 0 {
		return false
	}
	if !auth.VerifyPassword(u.PwHash, r.FormValue("current")) {
		s.throttle.Fail(key)
		return false
	}
	s.throttle.Success(key)
	return true
}

func (s *Server) settingsPassword(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	if !s.reauth(r) {
		s.settingsPage(w, r, &settingsData{}, map[string]string{"current": "Aktuelles Passwort falsch"})
		return
	}
	pw := r.FormValue("password")
	if err := auth.ValidatePassword(pw); err != nil {
		s.settingsPage(w, r, &settingsData{}, map[string]string{"password": err.Error()})
		return
	}
	if pw != r.FormValue("password2") {
		s.settingsPage(w, r, &settingsData{}, map[string]string{"password2": "Passwörter stimmen nicht überein"}) //nolint:gosec // form message, not a credential
		return
	}
	h, _ := auth.HashPassword(pw)
	if err := s.A.Store.SetPassword(r.Context(), u.ID, h); err != nil {
		s.fail(w, r, err, "/settings")
		return
	}
	s.audit(r, "password_changed", "")
	// all sessions were invalidated; start a fresh one
	u.PwHash = h
	_ = s.startSession(w, r, u, false)
	s.rememberDevice(w, r, u)
	s.redirect(w, r, "/settings")
}

func (s *Server) totpStart(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	secret := auth.NewTOTPSecret()
	s.settingsPage(w, r, &settingsData{TOTPSecret: secret, TOTPURI: auth.TOTPURI(secret, u.Username)}, nil)
}

func (s *Server) totpEnable(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	secret := strings.TrimSpace(r.FormValue("secret"))
	if _, ok := auth.VerifyTOTP(secret, r.FormValue("code"), time.Now()); !ok || len(secret) < 32 {
		s.settingsPage(w, r, &settingsData{TOTPSecret: secret, TOTPURI: auth.TOTPURI(secret, u.Username)}, map[string]string{"code": "Code ungültig – Uhrzeit des Geräts prüfen"})
		return
	}
	sealed, err := s.A.SealTOTP(u.ID, secret)
	if err != nil {
		s.fail(w, r, err, "/settings")
		return
	}
	if err := s.A.Store.SetTOTP(r.Context(), u.ID, sealed); err != nil {
		s.fail(w, r, err, "/settings")
		return
	}
	s.audit(r, "totp_enabled", "")
	s.flash(r, "ok", "Zwei-Faktor-Anmeldung aktiviert.")
	s.redirect(w, r, "/settings")
}

func (s *Server) totpDisable(w http.ResponseWriter, r *http.Request) {
	if !s.reauth(r) {
		s.settingsPage(w, r, &settingsData{}, map[string]string{"totpcurrent": "Aktuelles Passwort falsch"})
		return
	}
	if err := s.A.Store.SetTOTP(r.Context(), userFrom(r).ID, nil); err != nil {
		s.fail(w, r, err, "/settings")
		return
	}
	s.audit(r, "totp_disabled", "")
	s.flash(r, "warn", "Zwei-Faktor-Anmeldung deaktiviert.")
	s.redirect(w, r, "/settings")
}

// settingsNotify stores notification settings. Requires the current password so a hijacked
// session cannot silently disable alerting.
func (s *Server) settingsNotify(w http.ResponseWriter, r *http.Request) {
	if !s.reauth(r) {
		s.settingsPage(w, r, &settingsData{}, map[string]string{"notify": "Aktuelles Passwort falsch"})
		return
	}
	ns := notify.Settings{
		SMTPHost:  strings.TrimSpace(r.FormValue("smtp_host")),
		SMTPPort:  formInt(r, "smtp_port", 587),
		SMTPUser:  strings.TrimSpace(r.FormValue("smtp_user")),
		SMTPTLS:   r.FormValue("smtp_tls"),
		From:      strings.TrimSpace(r.FormValue("from")),
		OnWarning: formBool(r, "on_warning"),
		OnSuccess: formBool(r, "on_success"),
	}
	for _, t := range strings.FieldsFunc(r.FormValue("to"), func(c rune) bool { return c == ',' || c == ';' || c == '\n' || c == ' ' }) {
		ns.To = append(ns.To, strings.TrimSpace(t))
	}
	_, cur, _ := s.A.NotifyConfig(r.Context())
	var webhook, smtpPass *string
	if v := strings.TrimSpace(r.FormValue("webhook")); v != "" {
		webhook = &v
	} else if formBool(r, "webhook_clear") {
		empty := ""
		webhook = &empty
	}
	if v := r.FormValue("smtp_password"); v != "" {
		smtpPass = &v
	}
	check := notify.Secrets{WebhookURL: cur.WebhookURL}
	if webhook != nil {
		check.WebhookURL = *webhook
	}
	if err := ns.Validate(check); err != nil {
		s.settingsPage(w, r, &settingsData{}, map[string]string{"notify": err.Error()})
		return
	}
	if err := s.A.SaveNotifyConfig(r.Context(), ns, webhook, smtpPass); err != nil {
		s.fail(w, r, err, "/settings")
		return
	}
	s.audit(r, "notify_settings_changed", "")
	s.flash(r, "ok", "Benachrichtigungen gespeichert. Mit „Testnachricht senden“ prüfen.")
	s.redirect(w, r, "/settings#benachrichtigungen")
}

func (s *Server) settingsNotifyTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := s.A.TestNotify(ctx); err != nil {
		s.flash(r, "error", "Testnachricht fehlgeschlagen: "+err.Error())
	} else {
		s.flash(r, "ok", "Testnachricht gesendet.")
	}
	s.redirect(w, r, "/settings#benachrichtigungen")
}

func (s *Server) settingsMasterKey(w http.ResponseWriter, r *http.Request) {
	_ = s.A.Store.SetMeta(r.Context(), app.MetaMasterKeySaved, []byte("1"))
	s.audit(r, "master_key_backup_confirmed", "")
	s.flash(r, "ok", "Sicherung des Master-Keys bestätigt.")
	s.redirect(w, r, "/settings")
}
