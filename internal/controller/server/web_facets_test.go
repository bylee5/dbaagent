package server

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// TestBuildFacets: counts take the other groups into account, no box asked means all checked,
// values outside Fixed come after it sorted, and a value asked for that no item has stays.
func TestBuildFacets(t *testing.T) {
	type it struct{ env, kind string }
	items := []it{{"prod", "b"}, {"prod", "a"}, {"dev", "a"}, {"stg", "c"}}
	specs := []facetSpec[it]{
		envFacet(func(x it) string { return x.env }, false),
		{Key: "kind", Label: "종류", Of: func(x it) string { return x.kind }},
	}
	q := url.Values{"env": {"prod"}, "kind": {"a", "z"}}
	fs, shown := buildFacets(items, q, specs, nil)
	if len(shown) != 1 || shown[0] != (it{"prod", "a"}) {
		t.Fatalf("shown %v", shown)
	}
	got := func(f facet) string {
		var b []string
		for _, v := range f.Values {
			c := "-"
			if v.Checked {
				c = "+"
			}
			b = append(b, c+v.Value+":"+string(rune('0'+v.Count)))
		}
		return strings.Join(b, " ")
	}
	// env counts kind a or z: prod 1, stg 0, dev 1
	if g := got(fs[0]); g != "+prod:1 -stg:0 -dev:1" {
		t.Errorf("env: %s", g)
	}
	// kind counts env prod: a 1, b 1, c 0, z (asked, none) 0
	if g := got(fs[1]); g != "+a:1 -b:1 -c:0 +z:0" {
		t.Errorf("kind: %s", g)
	}
	fs, shown = buildFacets(items, url.Values{}, specs, nil)
	if len(shown) != 4 || got(fs[0]) != "+prod:2 +stg:1 +dev:1" {
		t.Errorf("no filter: %d %s", len(shown), got(fs[0]))
	}
}

// TestAlertsAuditFacets: the alert log and the audit log filter with boxes and count each value
// (docs/webui.md 6.0).
func TestAlertsAuditFacets(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	for i, a := range []api.AlertRecord{
		{Env: api.EnvProd, Severity: string(notify.Critical), Status: notify.StatusSent, Text: "prod down"},
		{Env: api.EnvDev, Severity: string(notify.Info), Status: notify.StatusOff, Text: "dev note"},
		{Severity: string(notify.Warning), Status: notify.StatusFailed, Text: "global thing"},
	} {
		a.At = clock.Add(time.Duration(-i) * time.Minute)
		if _, err := st.AddAlert(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	e.user("adm", api.EnvProd, api.RoleAdmin)
	e.user("adm", api.EnvDev, api.RoleAdmin)
	e.user("adm", api.EnvStg, api.RoleAdmin)
	c, _ := s.testSessionFor(t, "adm", "full")
	body := call(e.h, "GET", "/alerts?severity=critical&severity=warning", c, nil).Body.String()
	if !strings.Contains(body, "prod down") || !strings.Contains(body, "global thing") || strings.Contains(body, "dev note") {
		t.Errorf("severity boxes did not filter")
	}
	if !strings.Contains(body, `name="severity" value="info">`) || !strings.Contains(body, `name="env" value="global" checked>`) {
		t.Errorf("boxes not drawn as asked")
	}

	s.audit(ctx, "alice", "job.create", "db-prod-01", api.EnvProd, map[string]any{"via": "web"})
	s.audit(ctx, "agent:db-dev-01", "package.changed", "db-dev-01", api.EnvDev, map[string]any{"by": "manual"})
	body = call(e.h, "GET", "/audit?action=package.changed", c, nil).Body.String()
	if !strings.Contains(body, "db-dev-01") || strings.Contains(body, ">db-prod-01<") {
		t.Errorf("action box did not filter")
	}
	if !strings.Contains(body, `name="action" value="job.create">`) || !strings.Contains(body, `name="via" value="웹" checked>`) {
		t.Errorf("action and via boxes missing")
	}
}
