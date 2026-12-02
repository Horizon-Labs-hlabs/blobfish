package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebhookPayload(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
	}))
	defer srv.Close()
	err := Send(context.Background(), Settings{}, Secrets{WebhookURL: srv.URL}, Event{Severity: SevError, Kind: "run_failed", Title: "Backup x fehlgeschlagen", Body: "detail", Link: "https://bf/runs/1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got["text"].(string), "Backup x fehlgeschlagen") || got["content"] != got["text"] || got["severity"] != "error" {
		t.Fatalf("payload: %v", got)
	}
}

func TestWebhookErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	if err := Send(context.Background(), Settings{}, Secrets{WebhookURL: srv.URL}, Event{Title: "x"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidate(t *testing.T) {
	ok := Settings{SMTPHost: "mail.example.com", SMTPPort: 587, SMTPTLS: "starttls", From: "blobfish@example.com", To: []string{"ops@example.com"}}
	if err := ok.Validate(Secrets{WebhookURL: "https://hooks.example.com/x"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []Settings{
		{SMTPHost: "mail.example.com", SMTPPort: 25, SMTPTLS: "none", From: "a@b.c", To: []string{"d@e.f"}},
		{SMTPHost: "mail.example.com:25", SMTPPort: 25, SMTPTLS: "tls", From: "a@b.c", To: []string{"d@e.f"}},
		{SMTPHost: "mail.example.com", SMTPPort: 465, SMTPTLS: "tls", From: "nope", To: []string{"d@e.f"}},
		{SMTPHost: "mail.example.com", SMTPPort: 465, SMTPTLS: "tls", From: "a@b.c"},
	} {
		if s.Validate(Secrets{}) == nil {
			t.Errorf("accepted %+v", s)
		}
	}
	if (&Settings{}).Validate(Secrets{WebhookURL: "ftp://x"}) == nil {
		t.Error("bad webhook accepted")
	}
}

func TestWants(t *testing.T) {
	s := Settings{OnWarning: false}
	if s.Wants(Event{Kind: "run_warning"}) || !s.Wants(Event{Kind: "run_failed"}) || s.Wants(Event{Kind: "run_success"}) {
		t.Fatal("filter wrong")
	}
}
