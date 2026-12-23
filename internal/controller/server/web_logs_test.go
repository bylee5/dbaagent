package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

func TestChangeGraph(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	rows := []api.LogChangeRow{
		{TS: t0, DB: "shop", Object: "orders", Rows: 10},
		{TS: t0.Add(time.Minute), DB: "shop", Object: "orders", Rows: 30},
		{TS: t0.Add(5 * time.Minute), DB: "shop", Object: "orders", Rows: 5},
		{TS: t0.Add(2 * time.Minute), DB: "shop", Object: "items", Rows: 1},
		{TS: t0.Add(2 * time.Minute), Object: "(others)", Rows: 2},
	}
	svg, legend := changeGraph(rows)
	s := string(svg)
	if !strings.Contains(s, `<polyline fill="none" class="ln0"`) || !strings.Contains(s, `<circle`) || !strings.Contains(s, ">30<") ||
		strings.Contains(s, "style=") {
		t.Fatalf("svg %s", s)
	}
	if len(legend) != 3 || legend[0].Name != "shop.orders" || legend[0].Rows != 45 || legend[2].Name != "(others)" || legend[2].Class != "ln7" {
		t.Fatalf("legend %+v", legend)
	}
	// a gap of minutes without writes drops to zero between the points
	if !strings.Contains(s, "390.4,196.0 724.8,196.0") {
		t.Fatalf("points %s", s)
	}
	if g, l := changeGraph(nil); g != "" || l != nil {
		t.Fatal("empty graph")
	}
}

func TestAuthFailVerdict(t *testing.T) {
	h := &authFailHost{total: 19, spray: map[string]map[string]bool{"10.0.0.1": {"a": true, "b": true, "c": true, "d": true}}}
	if sev, _ := authFailVerdict(h, 20, 100, 5); sev != "" {
		t.Fatalf("19 failures, 4 users: %s", sev)
	}
	h.spray["10.0.0.1"]["e"] = true
	if sev, why := authFailVerdict(h, 20, 100, 5); sev != notify.Warning || !strings.Contains(why, "10.0.0.1 tried 5 users") {
		t.Fatalf("spray: %s %s", sev, why)
	}
	h.total = 20
	if sev, why := authFailVerdict(h, 20, 100, 5); sev != notify.Warning || why != "20 failures" {
		t.Fatalf("20: %s %s", sev, why)
	}
	h.total = 100
	if sev, _ := authFailVerdict(h, 20, 100, 5); sev != notify.Critical {
		t.Fatalf("100: %s", sev)
	}
	if got := topCounts(map[string]uint64{"a": 1, "b": 5, "": 3}, 2); got != "b 5, - 3" {
		t.Fatalf("top %q", got)
	}
	for v, ok := range map[string]bool{"-30m": true, "-7d": true, "2026-12-23 09:00": true, "2026-12-23T00:00:00Z": true, "yesterday": false} {
		if _, err := parseLogTime(v, time.Now()); (err == nil) != ok {
			t.Errorf("parseLogTime(%q) = %v", v, err)
		}
	}
}
