package app

import (
	"testing"
	"time"
)

func TestOverdue(t *testing.T) {
	loc := time.UTC
	last := time.Date(2026, 12, 1, 1, 5, 0, 0, loc) // daily 01:00 job finished at 01:05
	// next due 02.12. 01:00, grace = 12h (half the interval)
	if _, od := overdue("0 1 * * *", last, time.Date(2026, 12, 2, 12, 0, 0, 0, loc)); od {
		t.Error("within grace reported overdue")
	}
	due, od := overdue("0 1 * * *", last, time.Date(2026, 12, 2, 13, 30, 0, 0, loc))
	if !od || !due.Equal(time.Date(2026, 12, 2, 1, 0, 0, 0, loc)) {
		t.Errorf("missed run not detected: %v %v", due, od)
	}
	// hourly schedule: grace is the 1h minimum
	if _, od := overdue("0 * * * *", time.Date(2026, 12, 1, 10, 0, 30, 0, loc), time.Date(2026, 12, 1, 11, 50, 0, 0, loc)); od {
		t.Error("hourly within grace reported overdue")
	}
	if _, od := overdue("0 * * * *", time.Date(2026, 12, 1, 10, 0, 30, 0, loc), time.Date(2026, 12, 1, 12, 5, 0, 0, loc)); !od {
		t.Error("hourly overdue not detected")
	}
	// verification stale only after two missed cycles (weekly)
	lastVerify := time.Date(2026, 11, 1, 3, 10, 0, 0, loc) // Sunday
	if _, od := overdueN("0 3 * * 0", lastVerify, time.Date(2026, 11, 12, 0, 0, 0, 0, loc), 2); od {
		t.Error("verify stale too early")
	}
	if _, od := overdueN("0 3 * * 0", lastVerify, time.Date(2026, 11, 20, 0, 0, 0, 0, loc), 2); !od {
		t.Error("stale verify not detected")
	}
}
