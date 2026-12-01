// Package cron implements a small, dependency-free 5-field cron expression parser.
//
// Supported syntax per field: "*", numbers, ranges "a-b", steps "*/n" and "a-b/n",
// lists "a,b,c" and (for month/day-of-week) three-letter names. Macros: @hourly,
// @daily (@midnight), @weekly, @monthly, @yearly (@annually). As in Vixie cron,
// when both day-of-month and day-of-week are restricted, a day matches if either matches.
package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression.
type Schedule struct {
	minute, hour, dom, month, dow uint64
	domStar, dowStar              bool
	expr                          string
}

type bounds struct {
	min, max int
	names    map[string]int
}

var (
	minuteB = bounds{0, 59, nil}
	hourB   = bounds{0, 23, nil}
	domB    = bounds{1, 31, nil}
	monthB  = bounds{1, 12, map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}}
	dowB    = bounds{0, 7, map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}}
)

var macros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

// Parse parses a cron expression.
func Parse(expr string) (*Schedule, error) {
	e := strings.TrimSpace(expr)
	if len(e) > 200 {
		return nil, errors.New("cron expression too long")
	}
	if m, ok := macros[strings.ToLower(e)]; ok {
		e = m
	}
	f := strings.Fields(e)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields (minute hour day month weekday), got %d", len(f))
	}
	s := &Schedule{expr: strings.TrimSpace(expr)}
	var err error
	if s.minute, err = parseField(f[0], minuteB); err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	if s.hour, err = parseField(f[1], hourB); err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	if s.dom, err = parseField(f[2], domB); err != nil {
		return nil, fmt.Errorf("day of month: %w", err)
	}
	if s.month, err = parseField(f[3], monthB); err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	if s.dow, err = parseField(f[4], dowB); err != nil {
		return nil, fmt.Errorf("day of week: %w", err)
	}
	if s.dow&(1<<7) != 0 { // 7 == Sunday
		s.dow |= 1
		s.dow &^= 1 << 7
	}
	s.domStar = f[2] == "*" || f[2] == "?"
	s.dowStar = f[4] == "*" || f[4] == "?"
	return s, nil
}

func parseField(f string, b bounds) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(f, ",") {
		if part == "" {
			return 0, errors.New("empty list element")
		}
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepS)
			if err != nil || n < 1 || n > b.max {
				return 0, fmt.Errorf("invalid step %q", stepS)
			}
			step = n
		}
		lo, hi := b.min, b.max
		switch {
		case rng == "*" || rng == "?":
		case strings.Contains(rng, "-"):
			a, c, _ := strings.Cut(rng, "-")
			var err error
			if lo, err = value(a, b); err != nil {
				return 0, err
			}
			if hi, err = value(c, b); err != nil {
				return 0, err
			}
			if lo > hi {
				return 0, fmt.Errorf("invalid range %q", rng)
			}
		default:
			v, err := value(rng, b)
			if err != nil {
				return 0, err
			}
			lo = v
			if hasStep {
				hi = b.max
			} else {
				hi = v
			}
		}
		for i := lo; i <= hi; i += step {
			bits |= 1 << uint(i)
		}
	}
	return bits, nil
}

func value(s string, b bounds) (int, error) {
	if b.names != nil {
		if v, ok := b.names[strings.ToLower(s)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < b.min || v > b.max {
		return 0, fmt.Errorf("value %q out of range %d-%d", s, b.min, b.max)
	}
	return v, nil
}

// String returns the original expression.
func (s *Schedule) String() string { return s.expr }

func (s *Schedule) dayMatches(t time.Time) bool {
	domOK := s.dom&(1<<uint(t.Day())) != 0
	dowOK := s.dow&(1<<uint(t.Weekday())) != 0
	if s.domStar || s.dowStar {
		return domOK && dowOK
	}
	return domOK || dowOK
}

// Next returns the first activation strictly after t (minute precision), or the zero
// time if none exists within 5 years (e.g. "0 0 30 2 *").
func (s *Schedule) Next(t time.Time) time.Time {
	t = t.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	loc := t.Location()
	for t.Before(limit) {
		if s.month&(1<<uint(t.Month())) == 0 {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if s.hour&(1<<uint(t.Hour())) == 0 {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if s.minute&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
