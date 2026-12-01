package cron

import (
	"testing"
	"time"
)

func mustParse(t *testing.T, e string) *Schedule {
	t.Helper()
	s, err := Parse(e)
	if err != nil {
		t.Fatalf("%q: %v", e, err)
	}
	return s
}

func TestNext(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 17, 30, 0, time.UTC) // Tuesday
	cases := []struct{ expr, want string }{
		{"* * * * *", "2026-12-01T10:18:00Z"},
		{"*/15 * * * *", "2026-12-01T10:30:00Z"},
		{"0 3 * * *", "2026-12-02T03:00:00Z"},
		{"@daily", "2026-12-02T00:00:00Z"},
		{"@hourly", "2026-12-01T11:00:00Z"},
		{"0 3 * * 0", "2026-12-06T03:00:00Z"},
		{"0 3 * * sun", "2026-12-06T03:00:00Z"},
		{"0 3 * * 7", "2026-12-06T03:00:00Z"},
		{"30 2 1 * *", "2027-01-01T02:30:00Z"},
		{"0 0 1 jan *", "2027-01-01T00:00:00Z"},
		{"0 22 * * 1-5", "2026-12-01T22:00:00Z"},
		{"0 0 13 * 5", "2026-12-04T00:00:00Z"}, // Friday OR the 13th
		{"5,10 10 * * *", "2026-12-02T10:05:00Z"},
		{"0 0 29 2 *", "2028-02-29T00:00:00Z"},
	}
	for _, c := range cases {
		got := mustParse(t, c.expr).Next(base).Format(time.RFC3339)
		if got != c.want {
			t.Errorf("%q: got %s want %s", c.expr, got, c.want)
		}
	}
	if !mustParse(t, "0 0 30 2 *").Next(base).IsZero() {
		t.Error("impossible schedule should return zero time")
	}
}

func TestInvalid(t *testing.T) {
	for _, e := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "*/0 * * * *", "5-1 * * * *", "a * * * *", "* * * * 8", ",1 * * * *"} {
		if _, err := Parse(e); err == nil {
			t.Errorf("%q accepted", e)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"* * * * *", "*/5 1-3 * jan-mar mon", "@weekly", "1,2,3 */2 1-31/3 * 0-7"} {
		f.Add(s)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, e string) {
		s, err := Parse(e)
		if err != nil {
			return
		}
		n := s.Next(base)
		if !n.IsZero() && !n.After(base) {
			t.Fatalf("%q: next %v not after base", e, n)
		}
	})
}
