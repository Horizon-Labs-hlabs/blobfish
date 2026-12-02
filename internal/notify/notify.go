// Package notify delivers alerts (failed/incomplete backups, missed schedules, failed
// verifications) via a generic JSON webhook and/or e-mail (SMTP with TLS).
package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Severity of an event.
const (
	SevError = "error"
	SevWarn  = "warning"
	SevInfo  = "info"
)

// Event is one notification.
type Event struct {
	Severity string
	Kind     string // run_failed, run_warning, run_success, job_overdue, verify_stale, test
	Title    string
	Body     string
	Link     string
}

// Settings configure delivery. Secrets (webhook URL, SMTP password) are passed separately.
type Settings struct {
	SMTPHost  string   `json:"smtpHost"`
	SMTPPort  int      `json:"smtpPort"`
	SMTPUser  string   `json:"smtpUser"`
	SMTPTLS   string   `json:"smtpTLS"` // starttls | tls
	From      string   `json:"from"`
	To        []string `json:"to"`
	OnWarning bool     `json:"onWarning"`
	OnSuccess bool     `json:"onSuccess"`
}

// Secrets are the sealed parts of the settings.
type Secrets struct {
	WebhookURL   string
	SMTPPassword string
}

// Enabled reports whether any channel is configured.
func (s Settings) Enabled(sec Secrets) bool { return sec.WebhookURL != "" || s.SMTPHost != "" }

// Wants reports whether an event should be delivered according to the settings.
func (s Settings) Wants(e Event) bool {
	switch e.Kind {
	case "run_success":
		return s.OnSuccess
	case "run_warning":
		return s.OnWarning
	}
	return true
}

// Validate checks settings entered in the GUI.
func (s *Settings) Validate(sec Secrets) error {
	if sec.WebhookURL != "" {
		u, err := url.Parse(sec.WebhookURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return errors.New("Webhook-URL muss mit https:// beginnen")
		}
	}
	if s.SMTPHost == "" {
		return nil
	}
	if strings.ContainsAny(s.SMTPHost, " /:@") {
		return errors.New("SMTP-Server: nur Hostname angeben")
	}
	if s.SMTPPort <= 0 || s.SMTPPort > 65535 {
		return errors.New("SMTP-Port ungültig")
	}
	if s.SMTPTLS != "starttls" && s.SMTPTLS != "tls" {
		return errors.New("SMTP: STARTTLS oder TLS wählen (unverschlüsselt wird nicht unterstützt)")
	}
	if _, err := mail.ParseAddress(s.From); err != nil {
		return errors.New("Absenderadresse ungültig")
	}
	if len(s.To) == 0 {
		return errors.New("mindestens eine Empfängeradresse angeben")
	}
	for _, t := range s.To {
		if _, err := mail.ParseAddress(t); err != nil {
			return fmt.Errorf("Empfängeradresse %q ungültig", t)
		}
	}
	return nil
}

// Send delivers the event on all configured channels and returns the joined errors.
func Send(ctx context.Context, s Settings, sec Secrets, e Event) error {
	var errs []error
	if sec.WebhookURL != "" {
		if err := sendWebhook(ctx, sec.WebhookURL, e); err != nil {
			errs = append(errs, fmt.Errorf("webhook: %w", err))
		}
	}
	if s.SMTPHost != "" {
		if err := sendMail(ctx, s, sec.SMTPPassword, e); err != nil {
			errs = append(errs, fmt.Errorf("e-mail: %w", err))
		}
	}
	return errors.Join(errs...)
}

func icon(sev string) string {
	switch sev {
	case SevError:
		return "🔴"
	case SevWarn:
		return "🟠"
	}
	return "🟢"
}

func text(e Event) string {
	t := icon(e.Severity) + " blobfish: " + e.Title
	if e.Body != "" {
		t += "\n" + e.Body
	}
	if e.Link != "" {
		t += "\n" + e.Link
	}
	return t
}

func sendWebhook(ctx context.Context, u string, e Event) error {
	payload := map[string]any{
		"text":     text(e), // Slack, Mattermost, Rocket.Chat, Google Chat
		"content":  text(e), // Discord
		"title":    e.Title,
		"message":  e.Body,
		"severity": e.Severity,
		"event":    e.Kind,
		"link":     e.Link,
		"source":   "blobfish",
		"time":     time.Now().UTC().Format(time.RFC3339),
	}
	b, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "blobfish-notify")
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, Proxy: http.ProxyFromEnvironment},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func sendMail(ctx context.Context, s Settings, password string, e Event) error {
	addr := net.JoinHostPort(s.SMTPHost, strconv.Itoa(s.SMTPPort))
	tlsCfg := &tls.Config{ServerName: s.SMTPHost, MinVersion: tls.VersionTLS12}
	d := net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if s.SMTPTLS == "tls" {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, tlsCfg)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	c, err := smtp.NewClient(conn, s.SMTPHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if s.SMTPTLS == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("Server bietet kein STARTTLS an")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return err
		}
	}
	if s.SMTPUser != "" {
		if err := c.Auth(smtp.PlainAuth("", s.SMTPUser, password, s.SMTPHost)); err != nil {
			return err
		}
	}
	from, _ := mail.ParseAddress(s.From)
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	var to []string
	for _, t := range s.To {
		a, _ := mail.ParseAddress(t)
		if err := c.Rcpt(a.Address); err != nil {
			return err
		}
		to = append(to, a.String())
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	body := e.Body
	if e.Link != "" {
		body += "\n\n" + e.Link
	}
	msg := "From: " + from.String() + "\r\n" +
		"To: " + strings.Join(to, ", ") + "\r\n" +
		"Subject: " + mime.QEncoding.Encode("utf-8", icon(e.Severity)+" blobfish: "+e.Title) + "\r\n" +
		"Date: " + time.Now().Format(time.RFC1123Z) + "\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n" +
		"Auto-Submitted: auto-generated\r\n\r\n" +
		strings.ReplaceAll(body, "\n", "\r\n") + "\r\n"
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
