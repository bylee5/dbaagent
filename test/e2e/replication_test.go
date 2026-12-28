package e2e

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// TestReplicationWatch sends inventories whose MySQL replication changes (docs/ha.md 4, 5):
// alerts on stop, lag and recovery, and the server list and page show it.
func TestReplicationWatch(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	ag := e.enrolledClient(t, "db-rep")
	put := func(r *api.Replication) {
		t.Helper()
		if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true, Active: true, Replication: r}}}); err != nil {
			t.Fatal(err)
		}
	}
	ok := &api.Replication{Role: api.RoleReplica, Source: "db-src:3306", IO: "Yes", SQL: "Yes", LagSeconds: 2, ReadOnly: true}
	put(ok)
	put(ok)
	stopped := *ok
	stopped.SQL, stopped.Error = "No", "Error 1062 duplicate entry"
	put(&stopped)
	put(&stopped) // the same problem again: no second alert
	put(ok)
	lag := *ok
	lag.LagSeconds = 900
	put(&lag)

	alerts := func(text string) int {
		t.Helper()
		var n int
		deadline := time.Now().Add(5 * time.Second)
		for {
			as, err := e.op.ListAlerts(e.ctx, opclient.AlertQuery{Text: text})
			if err != nil {
				t.Fatal(err)
			}
			n = len(as)
			if n > 0 || time.Now().After(deadline) {
				return n
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for text, want := range map[string]int{
		"db-rep mysql: replication from db-src:3306 stopped: SQL No: Error 1062": 1,
		"replication recovered": 1,
		"replication lag 900s":  1,
	} {
		if got := alerts(text); got != want {
			t.Errorf("alerts %q: %d, want %d", text, got, want)
		}
	}

	if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)
	u, _ := url.Parse(base)
	w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "alice"), Path: "/"}})
	w.get("/servers")
	w.expect(200, "/servers", "db-rep")
	for _, s := range []string{"replica ← db-src:3306", "<span class=\"chip warn\">복제 지연 900초</span>"} { // the lag sits in the mysql line of the engine cell
		if !strings.Contains(w.body, s) {
			t.Errorf("server list lacks %q", s)
		}
	}
	w.get("/servers/db-rep")
	w.expect(200, "/servers/db-rep", "복제")
	for _, s := range []string{"db-src:3306", "read_only", "900초"} {
		if !strings.Contains(w.body, s) {
			t.Errorf("server page lacks %q", s)
		}
	}
}
