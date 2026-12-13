package web

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

func TestCloneName(t *testing.T) {
	taken := map[string]bool{"db": true}
	for _, want := range []string{"db (Kopie)", "db (Kopie 2)", "db (Kopie 3)"} {
		got := cloneName("db", taken)
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		taken[got] = true
	}
	// names at the length limit are shortened on a character boundary and stay unique
	long := strings.Repeat("ü", maxJobName/2)
	a := cloneName(long, nil)
	b := cloneName(long, map[string]bool{a: true})
	for _, n := range []string{a, b} {
		if len(n) > maxJobName || !utf8.ValidString(n) {
			t.Errorf("invalid name %q (%d bytes)", n, len(n))
		}
	}
	if a == b {
		t.Error("second clone has the same name")
	}
}

func TestRetentionParts(t *testing.T) {
	got := strings.Join(retentionParts(&store.Job{KeepLatest: 10, KeepHourly: 24, KeepWeekly: 4}), " · ")
	if want := "10 letzte · 24 stündlich · 4 wöchentlich"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
