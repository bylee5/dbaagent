// Package change plans the program changes of one server (docs/server-edit.md): which job
// each chosen action becomes, in which order, and when the steps may start. It is pure: the
// controller passes in the host's inventory and the clock.
package change

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DefaultWindow is the maintenance window of a server that has none set.
const DefaultWindow = "03:00-06:00"

// ImmediateWindow is how long an immediate change may wait to start (the job default).
const ImmediateWindow = 4 * time.Hour

// minInside is how much of the current maintenance window must be left to use it; with less
// the change goes to the next day's window (docs/server-edit.md 4.2).
const minInside = 30 * time.Minute

// Window is a daily maintenance window in a time zone, e.g. 03:00-06:00 Asia/Seoul. It may
// cross midnight (23:00-02:00).
type Window struct {
	Start, End int // minutes after midnight
}

// ParseWindow reads "HH:MM-HH:MM".
func ParseWindow(s string) (Window, error) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return Window{}, fmt.Errorf("maintenance window %q: want HH:MM-HH:MM", s)
	}
	st, err := parseClock(a)
	if err != nil {
		return Window{}, fmt.Errorf("maintenance window %q: %w", s, err)
	}
	en, err := parseClock(b)
	if err != nil {
		return Window{}, fmt.Errorf("maintenance window %q: %w", s, err)
	}
	if st == en {
		return Window{}, fmt.Errorf("maintenance window %q: start and end are the same", s)
	}
	return Window{Start: st, End: en}, nil
}

func parseClock(s string) (int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || len(h) != 2 || len(m) != 2 {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	return hh*60 + mm, nil
}

func (w Window) String() string {
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.Start/60, w.Start%60, w.End/60, w.End%60)
}

// Length is how long the window lasts.
func (w Window) Length() time.Duration {
	d := w.End - w.Start
	if d < 0 {
		d += 24 * 60
	}
	return time.Duration(d) * time.Minute
}

// Slot is when a change may run.
type Slot struct {
	Start, End time.Time
	// Now is set when now is inside a window with at least 30 minutes left: the change
	// starts at once and ends with that window.
	Now bool
}

// Next returns the window a change applied at now uses: the current one when at least 30
// minutes of it are left, otherwise the next one to start.
func (w Window) Next(now time.Time, loc *time.Location) Slot {
	l := now.In(loc)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	for d := -1; d <= 2; d++ {
		dd := day.AddDate(0, 0, d)
		s := time.Date(dd.Year(), dd.Month(), dd.Day(), w.Start/60, w.Start%60, 0, 0, loc)
		e := s.Add(w.Length())
		if !now.Before(s) && now.Before(e) && e.Sub(now) >= minInside {
			return Slot{Start: now, End: e, Now: true}
		}
		if s.After(now) {
			return Slot{Start: s, End: e}
		}
	}
	panic("unreachable: a daily window starts within two days")
}
