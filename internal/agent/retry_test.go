package agent

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestBackoffJitterAndCap(t *testing.T) {
	b := newBackoff(time.Second, 8*time.Second)
	want := []time.Duration{1, 2, 4, 8, 8, 8}
	for i, w := range want {
		w *= time.Second
		d := b.next()
		if d < w/2 || d > w {
			t.Fatalf("attempt %d: %v not in [%v, %v]", i, d, w/2, w)
		}
	}
	b.reset()
	if d := b.next(); d > time.Second {
		t.Fatalf("after reset: %v", d)
	}
	// jitter actually spreads values
	seen := map[time.Duration]bool{}
	for range 50 {
		b.reset()
		seen[b.next()] = true
	}
	if len(seen) < 10 {
		t.Fatalf("too little jitter: %d distinct values", len(seen))
	}
}

func TestOutageLogsSparsely(t *testing.T) {
	var buf bytes.Buffer
	o := newOutage(slog.New(slog.NewTextHandler(&buf, nil)), time.Hour)
	for range 100 {
		o.fail("heartbeat", errors.New("dial tcp: refused"))
	}
	o.ok()
	o.ok()
	o.fail("poll", errors.New("again"))
	got := strings.Count(buf.String(), "\n")
	if got != 3 { // first failure, recovery, new outage
		t.Fatalf("want 3 lines, got %d:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "failures=100") {
		t.Fatalf("recovery line should carry the failure count:\n%s", buf.String())
	}
}

func TestNeedsRenewal(t *testing.T) {
	nb := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	na := nb.Add(90 * 24 * time.Hour)
	for _, tc := range []struct {
		at   time.Duration
		want bool
	}{{0, false}, {59 * 24 * time.Hour, false}, {61 * 24 * time.Hour, true}, {100 * 24 * time.Hour, true}} {
		if got := needsRenewal(nb, na, nb.Add(tc.at)); got != tc.want {
			t.Errorf("day %v: %v", tc.at/(24*time.Hour), got)
		}
	}
}
