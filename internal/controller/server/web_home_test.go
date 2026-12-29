package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestHomePage: / gathers the servers' problems by kind (here an offline agent), the last day's critical and warning
// alerts and the system checks; info alerts and updates are left out.
func TestHomePage(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	e.user("op", api.EnvStg, api.RoleOperator)
	c, _ := s.testSessionFor(t, "op", "full")

	// nothing yet: all clear
	if b := call(e.h, "GET", "/", c, nil).Body.String(); !strings.Contains(b, "이상 없음") || !strings.Contains(b, `href="/" class="on"`) {
		t.Fatalf("empty: %.3000s", b)
	}

	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock})
	_, _ = st.TouchAgent(ctx, "a1", api.HeartbeatRequest{AgentVersion: "1.4.1", OS: "linux", Arch: "amd64"}, clock)
	_ = st.SetInventory(ctx, "a1", api.Inventory{Packages: []api.InstalledPackage{{Name: "mysql", EVR: "8.4.6-1.DBA"}},
		Instances: []api.Instance{{Engine: api.EngineMySQL, Version: "8.4.6", Active: true, Managed: true}}}, clock)
	if ok, err := st.MarkAgentOffline(ctx, "a1", clock.Add(time.Minute), clock); !ok || err != nil {
		t.Fatalf("offline: %v %v", ok, err)
	}
	_, _ = st.AddAlert(ctx, api.AlertRecord{At: clock.Add(-time.Hour), Env: api.EnvStg, Host: "db-stg-01", Severity: "critical", Text: "disk full on db-stg-01", Status: "off"})
	_, _ = st.AddAlert(ctx, api.AlertRecord{At: clock.Add(-time.Hour), Env: api.EnvStg, Severity: "info", Text: "an info line", Status: "off"})
	_, _ = st.AddAlert(ctx, api.AlertRecord{At: clock.Add(-48 * time.Hour), Env: api.EnvStg, Severity: "warning", Text: "two days ago", Status: "off"})

	b := call(e.h, "GET", "/", c, nil).Body.String()
	for _, want := range []string{
		`오프라인 1대`, `href="/servers?problem=offline"`, `<a class="mono" href="/servers/db-stg-01">db-stg-01</a>`, "agent가 5분 넘게 연락이 없습니다",
		`최근 24시간 얼럿 1`, "disk full on db-stg-01",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, not := range []string{"이상 없음", "an info line", "two days ago"} {
		if strings.Contains(b, not) {
			t.Errorf("unexpected %q", not)
		}
	}
	if t.Failed() {
		t.Logf("%.6000s", b)
	}
}
