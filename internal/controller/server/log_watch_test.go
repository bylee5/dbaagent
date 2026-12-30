package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestLogWatch(t *testing.T) {
	e := newDiagEnv(t)
	ctx := context.Background()
	put := func(sts ...api.LogSourceStatus) {
		t.Helper()
		var l []api.LogStatus
		for _, s := range sts {
			l = append(l, api.LogStatus{AgentID: e.prod.ID, Env: api.EnvProd, Hostname: e.prod.Hostname, LogSourceStatus: s, UpdatedAt: e.clock})
		}
		if err := e.st.PutLogStatus(ctx, l, e.prod.ID); err != nil {
			t.Fatal(err)
		}
	}
	texts := func() []string {
		var out []string
		for _, ev := range e.rec.events() {
			out = append(out, string(ev.Severity)+" "+ev.Text)
		}
		return out
	}
	step := func(d time.Duration, sts ...api.LogSourceStatus) {
		e.clock = e.clock.Add(d)
		put(sts...)
		e.s.logWatchPass(ctx)
	}
	slow := api.LogSourceStatus{Source: "mysql_slow", State: api.LogStateFailing, Error: "clickhouse: 503"}
	lag := api.LogSourceStatus{Source: "cw:c1/g", State: api.LogStateOK, LagSec: 1200}
	um := api.LogSourceStatus{Source: "ec2:ec2-cw/win-9/error", State: api.LogStateUnmapped}
	gap := api.LogSourceStatus{Source: "mysql_error", State: api.LogStateOK}

	step(0, slow, lag, um, gap)
	if got := texts(); len(got) != 1 || !strings.Contains(got[0], "win-9") || !strings.HasPrefix(got[0], "info") {
		t.Fatalf("first pass: %q", got)
	}
	step(10*time.Minute, slow, lag, um, gap)
	if n := len(texts()); n != 1 {
		t.Fatalf("before 15 min: %q", texts())
	}
	gap.Gaps = 2
	step(6*time.Minute, slow, lag, um, gap)
	got := texts()
	if len(got) != 4 {
		t.Fatalf("after 15 min: %q", got)
	}
	for _, want := range []string{"critical 로그 출처에 이상이 있습니다.\n출처: db-prod-01 mysql_slow\n상태: failing", "critical 로그 출처에 이상이 있습니다.\n출처: db-prod-01 cw:c1/g\n상태: ok", "info 교체된 로그 파일을 끝까지 읽지 못했습니다(빈 구간).\n출처: db-prod-01 mysql_error\n파일: 2개"} {
		found := false
		for _, g := range got {
			found = found || strings.HasPrefix(g, want)
		}
		if !found {
			t.Errorf("no %q in %q", want, got)
		}
	}
	// once only; recovery is info; unmapped again only the next day
	slow.State, slow.Error = api.LogStateOK, ""
	step(time.Minute, slow, lag, um, gap)
	got = texts()
	if len(got) != 5 || !strings.HasPrefix(got[4], "info 로그 출처가 회복됐습니다.\n출처: db-prod-01 mysql_slow") {
		t.Fatalf("recovery: %q", got)
	}
	step(24*time.Hour, slow, lag, um, gap)
	if got = texts(); len(got) != 6 || !strings.Contains(got[5], "win-9") {
		t.Fatalf("next day: %q", got)
	}
	// stale states (agent away) are left alone
	e.clock = e.clock.Add(time.Hour)
	e.s.logWatchPass(ctx)
	if n := len(texts()); n != 6 {
		t.Fatalf("stale: %q", texts())
	}
}
