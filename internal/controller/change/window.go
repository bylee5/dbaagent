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

// Window is a maintenance window in a time zone, e.g. 03:00-06:00 Asia/Seoul, every day or on
// some weekdays (docs/server-maintenance.md 13 #4). It may cross midnight (23:00-02:00); the
// weekday is the one it starts on.
type Window struct {
	Start, End int // minutes after midnight
	// Days is a set of weekdays (bit time.Weekday); 0 means every day.
	Days uint8
}

var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
var dayKo = []string{"일", "월", "화", "수", "목", "금", "토"}

// allDays is every weekday set.
const allDays = 1<<7 - 1

// ParseWindow reads "HH:MM-HH:MM", optionally after weekdays: "sat 03:00-06:00",
// "mon,thu 02:00-04:00".
func ParseWindow(s string) (Window, error) {
	s = strings.TrimSpace(s)
	var days uint8
	if d, rest, ok := strings.Cut(s, " "); ok && d != "" && (d[0] < '0' || d[0] > '9') {
		for _, n := range strings.Split(strings.ToLower(d), ",") {
			i := indexOf(dayNames, strings.TrimSpace(n))
			if i < 0 {
				return Window{}, fmt.Errorf("maintenance window %q: %q is not a weekday (sun, mon, ..., sat)", s, n)
			}
			days |= 1 << i
		}
		if days == allDays {
			days = 0
		}
		s = strings.TrimSpace(rest)
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return Window{}, fmt.Errorf("maintenance window %q: want [days ]HH:MM-HH:MM", s)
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
	return Window{Start: st, End: en, Days: days}, nil
}

func indexOf(xs []string, x string) int {
	for i, v := range xs {
		if v == x {
			return i
		}
	}
	return -1
}

// on reports whether the window starts on weekday d.
func (w Window) on(d time.Weekday) bool { return w.Days == 0 || w.Days&(1<<d) != 0 }

// days lists the window's weekdays from Monday, named by names.
func (w Window) days(names []string, sep string) string {
	var out []string
	for i := 1; i <= 7; i++ {
		if d := time.Weekday(i % 7); w.Days&(1<<d) != 0 {
			out = append(out, names[d])
		}
	}
	return strings.Join(out, sep)
}

// Ko is "매일 03:00-06:00" or "월·목 02:00-04:00".
func (w Window) Ko() string {
	if w.Days == 0 {
		return "매일 " + w.clock()
	}
	return w.days(dayKo, "·") + " " + w.clock()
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
	if w.Days == 0 {
		return w.clock()
	}
	return w.days(dayNames, ",") + " " + w.clock()
}

func (w Window) clock() string {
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
	for d := -1; d <= 8; d++ {
		dd := day.AddDate(0, 0, d)
		if !w.on(dd.Weekday()) {
			continue
		}
		s := time.Date(dd.Year(), dd.Month(), dd.Day(), w.Start/60, w.Start%60, 0, 0, loc)
		e := s.Add(w.Length())
		if !now.Before(s) && now.Before(e) && e.Sub(now) >= minInside {
			return Slot{Start: now, End: e, Now: true}
		}
		if s.After(now) {
			return Slot{Start: s, End: e}
		}
	}
	panic("unreachable: a window starts within a week")
}
