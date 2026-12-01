package web

import "testing"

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
