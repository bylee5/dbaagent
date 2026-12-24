package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestWebPermissionTable sends the same requests as the same people through the web and
// through the operator socket (docs/webui.md 5, 11): every allowlisted request must get the
// socket's answer, and everything else must not exist on the web. Two servers with the same
// data take the two paths, so a job one creates cannot change the other's answer.
func TestWebPermissionTable(t *testing.T) {
	roles := map[string][]api.UserRole{
		"vic": {{Env: api.EnvProd, Role: api.RoleViewer}, {Env: api.EnvDev, Role: api.RoleOperator}},
		"ops": {{Env: api.EnvStg, Role: api.RoleOperator}},
		"adm": {{Env: api.EnvProd, Role: api.RoleAdmin}, {Env: api.EnvStg, Role: api.RoleAdmin}, {Env: api.EnvDev, Role: api.RoleAdmin}},
	}
	setup := func() (*Server, http.Handler) {
		s, h, clock := webTestServer(t)
		ctx := context.Background()
		for user, rs := range roles {
			for _, r := range rs {
				r.User = user
				if err := s.store.SetUserRole(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.store.CreateWebUser(ctx, store.WebUser{User: user, PasswordHash: "x", CreatedAt: *clock, UpdatedAt: *clock}); err != nil {
				t.Fatal(err)
			}
		}
		for i, a := range []struct {
			host string
			env  api.Env
		}{{"db-prod", api.EnvProd}, {"db-stg", api.EnvStg}, {"db-dev", api.EnvDev}} {
			if err := s.store.UpsertAgent(ctx, api.Agent{ID: "a" + string(rune('1'+i)), Hostname: a.host, Env: a.env,
				CertSerial: string(rune('1' + i)), EnrolledAt: *clock}); err != nil {
				t.Fatal(err)
			}
		}
		return s, h
	}
	sock, _ := setup()
	sockMux := sock.operatorMux()
	webSrv, web := setup()

	const notOnWeb = -1 // the web must answer 404 (or 405): the route is not in the allowlist
	cases := []struct {
		name, method, path, body string
		web                      int // 0: same as the socket
	}{
		{"agents", "GET", "/v1/agents", "", 0},
		{"jobs", "GET", "/v1/jobs", "", 0},
		{"backup prod", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"backup","params":{"engine":"mysql"}}`, 0},
		{"backup stg", "POST", "/v1/jobs", `{"hostname":"db-stg","type":"backup","params":{"engine":"mysql"}}`, 0},
		{"backup dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"backup","params":{"engine":"mysql"}}`, 0},
		{"update prod, no confirm", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"update","params":{"engine":"mysql"}}`, http.StatusForbidden},
		{"update prod, confirm", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"update","params":{"engine":"mysql"},"confirm":"db-prod"}`, http.StatusForbidden},
		{"update prod, wrong confirm", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"update","params":{"engine":"mysql"},"confirm":"db-dev"}`, http.StatusForbidden},
		{"agent_update dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"agent_update"}`, http.StatusForbidden},
		{"restore dev into prod", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"restore","params":{"engine":"mysql","mode":"new-host","backup_id":"b1","source_host":"db-dev","source_env":"dev"}}`, 0},
		{"restore prod into stg", "POST", "/v1/jobs", `{"hostname":"db-stg","type":"restore","params":{"engine":"mysql","mode":"new-host","backup_id":"b1","source_host":"db-prod","source_env":"prod"}}`, 0},
		{"restore in-place dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"restore","params":{"engine":"mysql","mode":"in-place","backup_id":"b1"}}`, 0},
		{"pkg_versions prod", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"pkg_versions","params":{"repo":"mysql84"}}`, 0},
		{"upgrade_check prod", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"upgrade_check","params":{"program":"mysql","repo":"mysql97"}}`, 0},
		{"mongodb_fcv prod, no confirm", "POST", "/v1/jobs", `{"hostname":"db-prod","type":"mongodb_fcv"}`, 0},
		{"mongodb_fcv dev, confirm", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"mongodb_fcv","confirm":"db-dev"}`, 0},
		{"major_upgrade dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"major_upgrade","params":{"program":"mysql","repo":"mysql97"},"confirm":"db-dev"}`, http.StatusForbidden},
		{"exporter_install dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"exporter_install","params":{"exporter":"node_exporter"}}`, http.StatusForbidden},
		{"noop dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"noop"}`, http.StatusForbidden},
		{"policies", "GET", "/v1/backup-policies", "", 0},
		{"policy dev", "PUT", "/v1/backup-policies", `{"env":"dev","engine":"mysql","enabled":true,"cron":"0 3 * * *","tz":"Asia/Seoul","threads":2,"retention":{"daily":3},"binlog_days":3}`, 0},
		{"policy prod", "PUT", "/v1/backup-policies", `{"env":"prod","engine":"mysql","enabled":true,"cron":"0 3 * * *","tz":"Asia/Seoul","threads":2,"retention":{"daily":3},"binlog_days":3}`, 0},
		{"schedule backup stg", "POST", "/v1/schedules", `{"name":"stg-backup","cron":"0 4 * * *","job_type":"backup","params":{"engine":"mysql"},"target":{"env":"stg"}}`, 0},
		{"schedule update prod", "POST", "/v1/schedules", `{"name":"prod-up","cron":"0 4 * * *","job_type":"update","params":{"engine":"mysql"},"target":{"env":"prod"}}`, 0},
		{"schedule restore", "POST", "/v1/schedules", `{"name":"r","cron":"0 4 * * *","job_type":"restore","target":{"env":"dev"}}`, 0},
		{"schedules", "GET", "/v1/schedules", "", 0},
		{"diag list", "GET", "/v1/diag/captures", "", 0},
		{"diag capture dev", "POST", "/v1/diag/captures", `{"hostname":"db-dev","engine":"mysql"}`, 0},
		{"diag capture prod", "POST", "/v1/diag/captures", `{"hostname":"db-prod","engine":"mysql","run_time_sec":30}`, 0},
		{"diag get", "GET", "/v1/diag/captures/20261210T090000Z-aaaaaa", "", 0},
		{"diag file", "GET", "/v1/diag/captures/20261210T090000Z-aaaaaa/files/x-processlist", "", 0},
		{"diag view", "GET", "/v1/diag/captures/20261210T090000Z-aaaaaa/view/status", "", 0},
		{"diag search", "GET", "/v1/diag/captures/20261210T090000Z-aaaaaa/search?q=x", "", 0},
		{"diag download", "GET", "/v1/diag/captures/20261210T090000Z-aaaaaa/download", "", 0},
		{"diag delete", "DELETE", "/v1/diag/captures/20261210T090000Z-aaaaaa", "", 0},
		{"diag policies", "GET", "/v1/diag/policies", "", 0},
		{"diag policy dev", "GET", "/v1/diag/policies/db-dev?engine=mysql", "", 0},
		{"diag policy put dev", "PUT", "/v1/diag/policies/db-dev?engine=mysql", `{"enabled":false,"interval_sec":1,"run_time_sec":30,"cooldown_sec":300,"max_per_hour":4,"keep_days":30,"notify":"info","triggers":[]}`, 0},
		{"diag policy put prod", "PUT", "/v1/diag/policies/db-prod?engine=mysql", `{"enabled":false,"interval_sec":1,"run_time_sec":30,"cooldown_sec":300,"max_per_hour":4,"keep_days":30,"notify":"info","triggers":[]}`, 0},
		{"diag_capture job dev", "POST", "/v1/jobs", `{"hostname":"db-dev","type":"diag_capture","params":{"engine":"mysql"}}`, http.StatusForbidden}, // the web uses /v1/diag/captures
		{"audit", "GET", "/v1/audit", "", 0},
		{"alerts", "GET", "/v1/alerts", "", 0},
		{"secrets", "GET", "/v1/secrets", "", notOnWeb},
		{"roles", "PUT", "/v1/roles", `{"user":"x","env":"dev","role":"admin"}`, notOnWeb},
		{"tokens", "POST", "/v1/tokens", `{"hostname":"h","env":"dev"}`, notOnWeb},
		{"retention", "POST", "/v1/retention/run", "", notOnWeb},
		{"compat", "PUT", "/v1/compat", `{}`, notOnWeb},
		{"web users", "GET", "/v1/web/users", "", notOnWeb},
		{"rekey", "POST", "/v1/vault/rekey", "", notOnWeb},
	}

	type answer struct {
		code int
		msg  string
	}
	read := func(rec *httptest.ResponseRecorder) answer {
		a := answer{code: rec.Code}
		if rec.Code >= 400 {
			var e api.ErrorResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &e)
			a.msg = e.Error
		}
		return a
	}
	users := []string{"vic", "ops", "adm"}
	for _, user := range users {
		rs, err := sock.store.ListUserRoles(context.Background(), user)
		if err != nil {
			t.Fatal(err)
		}
		c, sess := webSrv.testSessionFor(t, user, store.SessionFull)
		allowed := map[int]int{} // socket 2xx per user: the table must not be all refusals
		var line []string
		for _, tc := range cases {
			var want answer
			if tc.web != notOnWeb { // the socket-only routes need a CA and a vault this server has not
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				rec := httptest.NewRecorder()
				sockMux.ServeHTTP(rec, withOperator(req, operator{User: user, Roles: rs}))
				if want = read(rec); want.code < 300 {
					allowed[want.code]++
				}
			}

			wreq := httptest.NewRequest(tc.method, "/api"+tc.path, strings.NewReader(tc.body))
			wreq.AddCookie(c)
			wreq.Header.Set("Origin", "https://example.com")
			wreq.Header.Set("X-CSRF-Token", sess.CSRF)
			wrec := httptest.NewRecorder()
			web.ServeHTTP(wrec, wreq)
			got := read(wrec)
			line = append(line, fmt.Sprintf("%s=%d", tc.name, got.code))

			switch tc.web {
			case 0:
				if got != want {
					t.Errorf("%s · %s: web %d %q, socket %d %q", user, tc.name, got.code, got.msg, want.code, want.msg)
				}
			case notOnWeb:
				if got.code != http.StatusNotFound && got.code != http.StatusMethodNotAllowed {
					t.Errorf("%s · %s: web %d, want 404 (not on the web)", user, tc.name, got.code)
				}
			default:
				if got.code != tc.web {
					t.Errorf("%s · %s: web %d %q, want %d", user, tc.name, got.code, got.msg, tc.web)
				}
			}
		}
		t.Logf("%s: %s", user, strings.Join(line, ", "))
		if len(allowed) == 0 {
			t.Errorf("%s: the socket allowed nothing; the table compares only refusals", user)
		}
	}
}
