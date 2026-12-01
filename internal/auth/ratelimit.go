package auth

import (
	"sync"
	"time"
)

// Throttle implements exponential backoff for failed login attempts per key
// (client IP and username are tracked independently).
type Throttle struct {
	mu      sync.Mutex
	entries map[string]*throttleEntry
	free    int           // failures allowed before backoff starts
	base    time.Duration // first backoff
	max     time.Duration // maximum backoff
	now     func() time.Time
}

type throttleEntry struct {
	failures int
	until    time.Time
	last     time.Time
}

// NewThrottle returns a throttle with sane defaults (5 free attempts, 2s..15min backoff).
func NewThrottle() *Throttle {
	return &Throttle{entries: map[string]*throttleEntry{}, free: 5, base: 2 * time.Second, max: 15 * time.Minute, now: time.Now}
}

// Blocked returns how long the key is still blocked (0 = allowed).
func (t *Throttle) Blocked(keys ...string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	var worst time.Duration
	for _, k := range keys {
		if e := t.entries[k]; e != nil && e.until.After(now) {
			if d := e.until.Sub(now); d > worst {
				worst = d
			}
		}
	}
	return worst
}

// Fail records a failed attempt.
func (t *Throttle) Fail(keys ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	for _, k := range keys {
		e := t.entries[k]
		if e == nil {
			e = &throttleEntry{}
			t.entries[k] = e
		}
		e.failures++
		e.last = now
		if e.failures > t.free {
			d := t.base << min(e.failures-t.free-1, 20)
			if d > t.max || d <= 0 {
				d = t.max
			}
			e.until = now.Add(d)
		}
	}
	if len(t.entries) > 10000 {
		t.gcLocked(now)
	}
}

// Success clears the failure counters.
func (t *Throttle) Success(keys ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range keys {
		delete(t.entries, k)
	}
}

func (t *Throttle) gcLocked(now time.Time) {
	for k, e := range t.entries {
		if now.Sub(e.last) > time.Hour && e.until.Before(now) {
			delete(t.entries, k)
		}
	}
}

// GC removes stale entries.
func (t *Throttle) GC() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gcLocked(t.now())
}
