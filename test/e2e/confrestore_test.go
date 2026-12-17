package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestConfRestore drives file backup step 4 (docs/conf-backup-redesign.md 13) through a real
// controller: POST /v1/conf/restores checks the copy and the roles, makes the manual file backup
// "복원 전: <key>" and a conf_restore job carrying the copy. The agent side is covered by
// internal/agent (TestConfRestoreJob).
func TestConfRestore(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	bucket := s3.Store(t, "dba-backups")
	e.srv.SetBucket(bucket)
	ag := e.enrolledClient(t, "db-r")
	pcfg := e.agentConfig(t, "db-rp", api.EnvProd)
	if err := client.Enroll(e.ctx, pcfg); err != nil {
		t.Fatal(err)
	}
	pag, err := client.Load(pcfg)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/etc/mysql/my.cnf"
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	// an engine copy in the default bucket, reported the way the agent does
	put := func(c *client.Client, env api.Env, host, content, change string) string {
		t.Helper()
		prefix := configfile.FilePrefix(string(env), host, "mysql", path, api.EngineMySQL)
		snap := api.ConfigSnapshot{Engine: api.EngineMySQL, Path: path, Content: content, SHA256: configfile.SHA256(content),
			DetectedAt: at, CheckedAt: at, Change: change}
		if change == api.ConfigDeleted {
			snap.Content, snap.SHA256 = "", ""
		}
		snap.Key = configfile.HistoryKey(prefix, at, snap.SHA256+change)
		raw, _ := json.Marshal(snap)
		if err := bucket.Put(e.ctx, snap.Key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		if err := c.PostConfigChange(e.ctx, api.ConfigChange{Engine: api.EngineMySQL, Path: path, Package: "mysql", Format: catalog.FormatINI,
			Change: change, NewKey: snap.Key, SHA256: snap.SHA256, DetectedAt: at, Location: api.LocationS3}); err != nil {
			t.Fatal(err)
		}
		return snap.Key
	}
	content := configfile.Redact(api.EngineMySQL, "[mysqld]\nport=3306\npassword=pw\n")
	key := put(ag, api.EnvDev, "db-r", content, api.ConfigInitial)

	t.Run("refused", func(t *testing.T) {
		for _, k := range []string{"", "backups/dev/db-x/mysql/config/my.cnf/history/a.json", "backups/dev/db-r/mysql/config/my.cnf/current.json"} {
			if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-r", Key: k}); status(err) != http.StatusBadRequest {
				t.Fatalf("key %q: %v", k, err)
			}
		}
		if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-nope", Key: key}); status(err) != http.StatusNotFound {
			t.Fatalf("no host: %v", err)
		}
		gone := put(ag, api.EnvDev, "db-r", "", api.ConfigDeleted)
		if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-r", Key: gone}); status(err) != http.StatusBadRequest {
			t.Fatalf("deleted file: %v", err)
		}
		// conf_restore cannot be created as a plain job
		if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-r", Type: "conf_restore", Params: json.RawMessage(`{}`)}); status(err) != http.StatusBadRequest {
			t.Fatalf("plain job: %v", err)
		}
	})

	t.Run("restore and restart", func(t *testing.T) {
		j, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-r", Key: key, Restart: true})
		if err != nil || j.Type != "conf_restore" || j.Hostname != "db-r" {
			t.Fatalf("%+v %v", j, err)
		}
		var p api.ConfRestoreParams
		if err := json.Unmarshal(j.Params, &p); err != nil || p.Key != key || p.Content != content || p.SHA256 != configfile.SHA256(content) ||
			!p.Restart || p.Path != path || p.Package != "mysql" || p.SetID == "" {
			t.Fatalf("params %+v %v", p, err)
		}
		cs, err := e.op.GetConfBackup(e.ctx, p.SetID)
		if err != nil || cs.Note != "복원 전: "+key || cs.JobID != j.ID {
			t.Fatalf("set %+v %v", cs, err)
		}
		audits, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Action: "conf.restore", Target: key})
		if err != nil || len(audits) != 1 || !strings.Contains(string(audits[0].Params), `"unit":"mysqld.service"`) {
			t.Fatalf("audit %+v %v", audits, err)
		}
		got, err := ag.NextJob(e.ctx, time.Second)
		if err != nil || got == nil || got.ID != j.ID {
			t.Fatalf("next %+v %v", got, err)
		}
		res, _ := json.Marshal(api.ConfRestoreResult{Path: path, Changed: true, Restarted: true, Unit: "mysqld.service"})
		for _, st := range []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded} {
			ev := api.JobEvent{State: st}
			if st == api.JobSucceeded {
				ev.Result = res
			}
			if _, err := ag.Report(e.ctx, j.ID, ev); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("web: the restore form", func(t *testing.T) {
		base := e.startWeb(t)
		if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true}}}); err != nil {
			t.Fatal(err)
		}
		// a newer copy: the older one gets a 복원 button in the history
		at = at.Add(time.Minute)
		newer := put(ag, api.EnvDev, "db-r", configfile.Redact(api.EngineMySQL, "[mysqld]\nport=3307\npassword=pw\n"), api.ConfigModified)
		row := "/config?host=db-r&amp;engine=mysql&amp;from=" + url.QueryEscape(key) + "&amp;to=" + url.QueryEscape(newer) + "&amp;restore=1#restore"
		w := e.newWebClient(t, base)
		u, _ := url.Parse(base)
		for _, role := range []api.Role{api.RoleViewer, api.RoleOperator} {
			if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: role}); err != nil {
				t.Fatal(err)
			}
			w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "alice"), Path: "/"}})
			w.get("/config?host=db-r&engine=mysql&key=" + url.QueryEscape(key))
			w.expect(200, "/config", "my.cnf")
			has := strings.Contains(w.body, "data-conf-restore")
			if has != (role == api.RoleOperator) {
				t.Fatalf("%s: restore form %v: %.3000s", role, has, w.body)
			}
			if has && (!strings.Contains(w.body, "mysqld.service") || !strings.Contains(w.body, `value="`+key+`"`)) {
				t.Fatalf("form: %.3000s", w.body)
			}
			if strings.Contains(w.body, row) != has || strings.Count(w.body, "&amp;restore=1#restore") != map[bool]int{true: 1}[has] {
				t.Fatalf("%s: row button: %.4000s", role, w.body)
			}
		}
		// the row's button: that copy against the newest, the form open with it chosen
		w.get(strings.ReplaceAll(row, "&amp;", "&"))
		w.expect(200, "/config", `id="restore" open`)
		if !strings.Contains(w.body, `value="`+key+`" checked`) {
			t.Fatalf("chosen copy: %.4000s", w.body)
		}
	})

	t.Run("prod: admin and the host name", func(t *testing.T) {
		pkey := put(pag, api.EnvProd, "db-rp", content, api.ConfigInitial)
		if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "tester", Env: api.EnvProd, Role: api.RoleOperator}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-rp", Key: pkey, Confirm: "db-rp"}); status(err) != http.StatusForbidden {
			t.Fatalf("operator: %v", err)
		}
		if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "tester", Env: api.EnvProd, Role: api.RoleAdmin}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-rp", Key: pkey}); status(err) != http.StatusPreconditionRequired {
			t.Fatalf("no confirm: %v", err)
		}
		// another host's copy is not this host's
		if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-rp", Key: key, Confirm: "db-rp"}); status(err) != http.StatusBadRequest {
			t.Fatalf("dev copy onto prod: %v", err)
		}
		if _, err := e.op.RestoreConf(e.ctx, api.ConfRestoreRequest{Hostname: "db-rp", Key: pkey, Confirm: "db-rp"}); err != nil {
			t.Fatal(err)
		}
	})
}
