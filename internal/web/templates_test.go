package web

import (
	"net/http"
	"testing"
)

// TestTemplatesParse ensures all embedded templates parse.
func TestTemplatesParse(t *testing.T) {
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"setup", "login", "totp", "unlock", "dashboard", "connections", "connection", "repositories",
		"repository_new", "repository", "jobs", "job", "runs", "run", "snapshots", "snapshot_list", "browse", "restore", "settings"} {
		if s.pages[n] == nil {
			t.Errorf("page %s missing", n)
		}
	}
}

func TestClientIPBehindProxy(t *testing.T) {
	r, _ := http.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.18.0.5:41000"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 10.1.2.3")
	trustProxy = false
	if ip := clientIP(r); ip != "172.18.0.5" {
		t.Fatalf("without proxy trust: %s", ip)
	}
	trustProxy = true
	defer func() { trustProxy = false }()
	if ip := clientIP(r); ip != "10.1.2.3" {
		t.Fatalf("behind proxy: %s (spoofed left-most entry must be ignored)", ip)
	}
}
