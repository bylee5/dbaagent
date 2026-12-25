package e2e

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestPostgreSQLWeb renders the pages of a PostgreSQL server (docs/postgresql.md 11): the DB
// backup card with its WAL PITR, the policy form, the manual backup and the restore pages.
func TestPostgreSQLWeb(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	ag := e.enrolledClient(t, "db-pg")
	if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EnginePostgreSQL, Managed: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)
	u, _ := url.Parse(base)
	w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "alice"), Path: "/"}})
	w.csrf = "screenshot-csrf-token-000000000000000000000"

	// a policy without a method gets the engine's default (physical) and PITR
	if code := w.api("PUT", "/v1/backup-policies", `{"env":"dev","hostname":"db-pg","engine":"postgresql","enabled":true,"cron":"0 4 * * *","tz":"Asia/Seoul","threads":4,"pitr":true,"binlog_days":7,"retention":{"daily":7,"weekly":4,"monthly":12}}`, true); code != 200 {
		t.Fatalf("policy %d %s", code, w.body)
	}
	if !strings.Contains(w.body, `"method":"physical"`) {
		t.Fatalf("policy method: %s", w.body)
	}
	// incremental is MySQL's only
	if code := w.api("PUT", "/v1/backup-policies", `{"env":"dev","hostname":"db-pg","engine":"postgresql","enabled":true,"method":"physical","mode":"incremental","cron":"0 4 * * *","tz":"Asia/Seoul","threads":4}`, true); code != 400 {
		t.Fatalf("incremental policy %d %s", code, w.body)
	}

	w.get("/servers/db-pg")
	w.expect(200, "/servers/db-pg", "postgresql")
	for _, s := range []string{"DB백업", "WAL 7일"} {
		if !strings.Contains(w.body, s) {
			t.Errorf("server page lacks %q", s)
		}
	}
	w.get("/policies?edit=dev/db-pg/postgresql")
	w.expect(200, "/policies", "pg_basebackup")
	w.get("/backups/new")
	w.expect(200, "/backups/new", "pg_dump")
	w.get("/restore")
	w.expect(200, "/restore", "PostgreSQL")
}
