package server

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

func TestBarsAndStates(t *testing.T) {
	s := string(barsSVG([]uint64{0, 5, 10}, 10, "rows <x>"))
	if !strings.Contains(s, `<rect x="4" y="9.0" width="3" height="9.0">`) || !strings.Contains(s, `aria-label="rows &lt;x&gt;"`) ||
		strings.Contains(s, "style=") {
		t.Fatalf("svg %s", s)
	}
	if barsSVG(nil, 0, "") != "" {
		t.Fatal("empty bars")
	}
	for _, c := range []struct {
		st   api.LogStatus
		want string
	}{
		{api.LogStatus{State: api.LogStateOK, LagSec: 10}, "ok"},
		{api.LogStatus{State: api.LogStateOK, LagSec: 3600}, "lag"},
		{api.LogStatus{State: api.LogStateFailing}, "error"},
		{api.LogStatus{State: api.LogStateStopped}, "error"},
		{api.LogStatus{State: api.LogStateWaiting}, "waiting"},
	} {
		if got, _ := logStateOf(c.st); got != c.want {
			t.Errorf("%+v: %s, want %s", c.st, got, c.want)
		}
	}
	for src, table := range map[string]string{"mysql_slow": "slow", "mysql_general": "queries", "mysql_audit": "queries",
		"mysql_binlog": "changes", "mongod_oplog": "changes", "mysql_error": "logs", "journal:system": "logs"} {
		if q := logSearchQuery(src, url.Values{}); q != "table="+table {
			t.Errorf("%s: %s", src, q)
		}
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
