package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/notify"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/secrets"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

// Meta keys for notification settings and confirmations.
const (
	MetaNotify          = "notify"
	MetaNotifyWebhook   = "notify_webhook"
	MetaNotifySMTPPass  = "notify_smtp_password" //nolint:gosec // name of the setting
	MetaMasterKeySaved  = "master_key_confirmed"
	minGrace            = time.Hour
	verifyStaleMultiple = 2
)

var (
	aadNotifyWebhook  = secrets.AAD("meta", MetaNotifyWebhook, 0)
	aadNotifySMTPPass = secrets.AAD("meta", MetaNotifySMTPPass, 0)
)

// NotifyConfig returns the notification settings and decrypted secrets.
func (a *App) NotifyConfig(ctx context.Context) (notify.Settings, notify.Secrets, error) {
	s := notify.Settings{OnWarning: true}
	if raw, err := a.Store.GetMeta(ctx, MetaNotify); err != nil {
		return s, notify.Secrets{}, err
	} else if raw != nil {
		_ = json.Unmarshal(raw, &s)
	}
	var sec notify.Secrets
	if ct, _ := a.Store.GetMeta(ctx, MetaNotifyWebhook); len(ct) > 0 {
		v, err := a.Box.OpenString(aadNotifyWebhook, ct)
		if err != nil {
			return s, sec, err
		}
		sec.WebhookURL = v
	}
	if ct, _ := a.Store.GetMeta(ctx, MetaNotifySMTPPass); len(ct) > 0 {
		v, err := a.Box.OpenString(aadNotifySMTPPass, ct)
		if err != nil {
			return s, sec, err
		}
		sec.SMTPPassword = v
	}
	return s, sec, nil
}

// SaveNotifyConfig stores settings; nil secret pointers keep the existing values.
func (a *App) SaveNotifyConfig(ctx context.Context, s notify.Settings, webhook, smtpPass *string) error {
	b, _ := json.Marshal(s)
	if err := a.Store.SetMeta(ctx, MetaNotify, b); err != nil {
		return err
	}
	seal := func(key, aad string, v *string) error {
		if v == nil {
			return nil
		}
		if *v == "" {
			return a.Store.SetMeta(ctx, key, []byte{})
		}
		ct, err := a.Box.SealString(aad, *v)
		if err != nil {
			return err
		}
		return a.Store.SetMeta(ctx, key, ct)
	}
	if err := seal(MetaNotifyWebhook, aadNotifyWebhook, webhook); err != nil {
		return err
	}
	return seal(MetaNotifySMTPPass, aadNotifySMTPPass, smtpPass)
}

// Link builds an absolute link to a GUI path (empty without BLOBFISH_PUBLIC_URL).
func (a *App) Link(path string) string {
	if a.Cfg.PublicURL == "" {
		return ""
	}
	return a.Cfg.PublicURL + path
}

// Notify delivers an event asynchronously (never blocks or fails the caller).
func (a *App) Notify(e notify.Event) {
	if a.Locked() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s, sec, err := a.NotifyConfig(ctx)
		if err != nil || !s.Enabled(sec) || !s.Wants(e) {
			return
		}
		if err := notify.Send(ctx, s, sec, e); err != nil {
			a.Log.Error("notification failed", "event", e.Kind, "err", err)
			a.Store.Audit(ctx, "system", "", "notify_failed", err.Error())
		}
	}()
}

// notifyRun emits an event for a finished run.
func (a *App) notifyRun(run *store.Run, status, errMsg string) {
	link := a.Link("/runs/" + strconv.FormatInt(run.ID, 10))
	switch status {
	case store.RunFailed:
		a.Notify(notify.Event{Severity: notify.SevError, Kind: "run_failed", Title: run.Title + " fehlgeschlagen", Body: errMsg, Link: link})
	case store.RunWarning:
		a.Notify(notify.Event{Severity: notify.SevWarn, Kind: "run_warning", Title: run.Title + " mit Warnungen beendet",
			Body: "Nicht alle Objekte wurden verarbeitet oder der Schrumpf-Schutz hat ausgelöst. Details im Lauf-Protokoll.", Link: link})
	case store.RunSuccess:
		a.Notify(notify.Event{Severity: notify.SevInfo, Kind: "run_success", Title: run.Title + " erfolgreich", Link: link})
	}
}

// Problem is one health finding shown on the dashboard and counted by /healthz/backups.
type Problem struct {
	Severity string // error | warn
	Key      string // stable identifier for de-duplicating notifications
	Text     string
	Link     string
}

// Health evaluates the backup state: failed/incomplete last runs, missed schedules,
// stale or failed verifications, unconfirmed key material.
func (a *App) Health(ctx context.Context, now time.Time) ([]Problem, error) {
	var ps []Problem
	if a.Locked() {
		ps = append(ps, Problem{"error", "locked", "blobfish ist gesperrt – Zugangsdaten nicht verfügbar, geplante Backups laufen nicht.", "/unlock"})
	}
	jobs, err := a.Store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if !j.Enabled {
			continue
		}
		link := "/jobs/" + strconv.FormatInt(j.ID, 10)
		if last, _ := a.Store.LastRunForJob(ctx, j.ID); last != nil && !last.Active() {
			switch last.Status {
			case store.RunFailed:
				ps = append(ps, Problem{"error", fmt.Sprintf("job-failed-%d-%d", j.ID, last.ID), "Letztes Backup von „" + j.Name + "“ ist fehlgeschlagen.", "/runs/" + strconv.FormatInt(last.ID, 10)})
			case store.RunWarning:
				ps = append(ps, Problem{"warn", fmt.Sprintf("job-warn-%d-%d", j.ID, last.ID), "Letztes Backup von „" + j.Name + "“ ist unvollständig oder der Schrumpf-Schutz hat ausgelöst.", "/runs/" + strconv.FormatInt(last.ID, 10)})
			}
		}
		if j.Schedule == "" || a.Runner.ActiveForJob(j.ID) {
			continue
		}
		base := j.CreatedAt
		if t, _ := a.Store.LastFinished(ctx, store.KindBackup, j.ID, 0, store.RunSuccess, store.RunWarning); t != nil {
			base = *t
		}
		if due, ok := overdue(j.Schedule, base, now); ok {
			ps = append(ps, Problem{"error", fmt.Sprintf("job-overdue-%d-%d", j.ID, base.Unix()),
				fmt.Sprintf("Backup „%s“ ist überfällig: letzte erfolgreiche Sicherung %s, fällig war %s.", j.Name, fmtTime(base, j.CreatedAt), due.Local().Format("02.01.2006 15:04")), link})
		}
	}
	repos, err := a.Store.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		link := "/repositories/" + strconv.FormatInt(r.ID, 10)
		if !r.KitConfirmed {
			ps = append(ps, Problem{"warn", fmt.Sprintf("kit-%d", r.ID), "Recovery-Kit für Repository „" + r.Name + "“ wurde noch nicht als sicher aufbewahrt bestätigt.", link})
		}
		if !r.Initialized {
			continue
		}
		if last, _ := a.Store.LastRunOfKind(ctx, store.KindVerify, r.ID); last != nil && last.Status == store.RunFailed {
			ps = append(ps, Problem{"error", fmt.Sprintf("verify-failed-%d-%d", r.ID, last.ID), "Letzte Verifikation von „" + r.Name + "“ ist fehlgeschlagen – Snapshots möglicherweise beschädigt.", "/runs/" + strconv.FormatInt(last.ID, 10)})
		}
		if r.VerifySchedule != "" {
			base := r.CreatedAt
			if t, _ := a.Store.LastFinished(ctx, store.KindVerify, 0, r.ID, store.RunSuccess); t != nil {
				base = *t
			}
			if due, ok := overdueN(r.VerifySchedule, base, now, verifyStaleMultiple); ok {
				ps = append(ps, Problem{"warn", fmt.Sprintf("verify-stale-%d-%d", r.ID, base.Unix()),
					fmt.Sprintf("Repository „%s“ wurde seit %s nicht erfolgreich verifiziert (fällig seit %s).", r.Name, fmtTime(base, r.CreatedAt), due.Local().Format("02.01.2006")), link})
			}
		}
	}
	if v, _ := a.Store.GetMeta(ctx, MetaMasterKeySaved); string(v) != "1" {
		ps = append(ps, Problem{"warn", "masterkey", "Sicherung des Master-Keys bzw. der Master-Passphrase noch nicht bestätigt (Einstellungen).", "/settings"})
	}
	return ps, nil
}

func fmtTime(t, created time.Time) string {
	if t.Equal(created) {
		return "noch nie"
	}
	return t.Local().Format("02.01.2006 15:04")
}

// overdue reports whether the run expected after base (plus a grace period) is missing.
func overdue(expr string, base, now time.Time) (time.Time, bool) { return overdueN(expr, base, now, 1) }

func overdueN(expr string, base, now time.Time, n int) (time.Time, bool) {
	due := base
	for i := 0; i < n; i++ {
		next, err := NextRun(expr, due)
		if err != nil || next == nil {
			return time.Time{}, false
		}
		due = *next
	}
	following, err := NextRun(expr, due)
	grace := minGrace
	if err == nil && following != nil {
		if g := following.Sub(due) / 2; g > grace {
			grace = g
		}
	}
	return due, now.After(due.Add(grace))
}

// watchdog notifies about new health problems once (per problem key).
type watchdog struct {
	mu       sync.Mutex
	notified map[string]bool
	last     time.Time
}

func (a *App) watch(ctx context.Context, now time.Time) {
	w := &a.wd
	w.mu.Lock()
	defer w.mu.Unlock()
	if now.Sub(w.last) < 5*time.Minute {
		return
	}
	w.last = now
	ps, err := a.Health(ctx, now)
	if err != nil {
		a.Log.Error("health check", "err", err)
		return
	}
	if w.notified == nil {
		w.notified = map[string]bool{}
	}
	current := map[string]bool{}
	for _, p := range ps {
		current[p.Key] = true
		// run failures are already notified when the run ends; only alert on silent problems
		if w.notified[p.Key] || !isSilentProblem(p.Key) {
			continue
		}
		w.notified[p.Key] = true
		sev := notify.SevWarn
		if p.Severity == "error" {
			sev = notify.SevError
		}
		a.Notify(notify.Event{Severity: sev, Kind: "health", Title: p.Text, Link: a.Link(p.Link)})
	}
	for k := range w.notified {
		if !current[k] {
			delete(w.notified, k)
		}
	}
}

func isSilentProblem(key string) bool {
	for _, p := range []string{"job-overdue-", "verify-stale-"} {
		if len(key) >= len(p) && key[:len(p)] == p {
			return true
		}
	}
	return false
}

// ErrNoNotify is returned by TestNotify when nothing is configured.
var ErrNoNotify = errors.New("keine Benachrichtigung konfiguriert")

// TestNotify sends a test event synchronously.
func (a *App) TestNotify(ctx context.Context) error {
	s, sec, err := a.NotifyConfig(ctx)
	if err != nil {
		return err
	}
	if !s.Enabled(sec) {
		return ErrNoNotify
	}
	return notify.Send(ctx, s, sec, notify.Event{Severity: notify.SevInfo, Kind: "test", Title: "Testnachricht",
		Body: "Benachrichtigungen von blobfish sind korrekt eingerichtet.", Link: a.Link("/")})
}
