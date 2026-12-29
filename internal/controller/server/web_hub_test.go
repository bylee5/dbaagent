package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestHubOf(t *testing.T) {
	for path, want := range map[string][2]string{
		"/servers/db-1":             {"db-1", "overview"},
		"/servers/db-1/edit":        {"db-1", "edit"},
		"/servers/db-1/review?x=1":  {"db-1", "edit"},
		"/backups?host=db-1":        {"db-1", "backups"},
		"/backups?host=db-1&host=x": {"", "backups"},
		"/backups?host=db-*":        {"", "backups"},
		"/jobs/j-1?host=db-1":       {"db-1", "jobs"},
		"/logs/search?host=db-1":    {"db-1", "logs"},
		"/alerts?q=db-1":            {"db-1", "alerts"},
		"/audit?target=db-1":        {"db-1", "audit"},
		"/servers":                  {"", ""},
		"/storage?host=db-1":        {"", ""},
	} {
		h, tab := hubOf(httptest.NewRequest("GET", path, nil))
		if h != want[0] || (want[0] != "" && tab != want[1]) {
			t.Errorf("%s: %q %q, want %v", path, h, tab, want)
		}
	}
}

// TestServerHub: the server page and a list filtered to that server show the same tabs; a
// server the user cannot see, or a filter over several, shows none.
func TestServerHub(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	for _, a := range []api.Agent{{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg}, {ID: "a2", Hostname: "db-prod-01", Env: api.EnvProd}} {
		a.EnrolledAt = clock
		_ = st.UpsertAgent(ctx, a)
		_, _ = st.TouchAgent(ctx, a.ID, api.HeartbeatRequest{AgentVersion: "1.4.1", OS: "linux", Arch: "amd64"}, clock)
	}
	e.user("op", api.EnvStg, api.RoleOperator)
	c, _ := s.testSessionFor(t, "op", "full")

	b := call(e.h, "GET", "/servers/db-stg-01", c, nil).Body.String()
	if !strings.Contains(b, `<nav aria-label="서버 db-stg-01" class="hub">`) || !strings.Contains(b, `href="/servers/db-stg-01" class="on" aria-current="page">개요</a>`) ||
		!strings.Contains(b, `href="/backups?host=db-stg-01">DB백업</a>`) || !strings.Contains(b, `href="/servers/db-stg-01/edit">수정</a>`) {
		t.Fatalf("server page: %.4000s", b)
	}
	b = call(e.h, "GET", "/jobs?host=db-stg-01", c, nil).Body.String()
	if !strings.Contains(b, `href="/jobs?host=db-stg-01" class="on" aria-current="page">실행이력</a>`) ||
		!strings.Contains(b, `href="/jobs" class="on">실행이력</a>`) {
		t.Fatalf("jobs of one host: %.4000s", b)
	}
	for _, p := range []string{"/jobs", "/jobs?host=db-prod-01"} {
		if b := call(e.h, "GET", p, c, nil).Body.String(); strings.Contains(b, `class="hub"`) {
			t.Errorf("%s: a hub", p)
		}
	}
}
