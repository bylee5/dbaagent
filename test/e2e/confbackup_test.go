package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestConfBackup drives conf backup step 1 (docs/conf-backup-redesign.md 14) through a real
// controller: policies per server that start off, bulk apply with the prod rule, manual conf
// backups and their deletion, the copy a backup takes while the policy is off, and retention.
func TestConfBackup(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	bucket := s3.Store(t, "dba-backups")
	e.srv.SetBucket(bucket)
	ag := e.enrolledClient(t, "db-n")
	pcfg := e.agentConfig(t, "db-p", api.EnvProd)
	if err := client.Enroll(e.ctx, pcfg); err != nil {
		t.Fatal(err)
	}

	t.Run("policies start off", func(t *testing.T) {
		ps, err := e.op.ListConfPolicies(e.ctx, "")
		if err != nil || len(ps) != 2 || ps[0].Hostname != "db-p" || ps[1].Hostname != "db-n" {
			t.Fatalf("%+v %v", ps, err)
		}
		for _, p := range ps {
			if p.Enabled || !p.Builtin || p.IntervalMin != 5 || p.KeepDays != 400 || p.KeepMin != 10 {
				t.Fatalf("default %+v", p)
			}
		}
		if p, err := ag.ConfPolicy(e.ctx); err != nil || p.Enabled || p.Hostname != "db-n" {
			t.Fatalf("agent view %+v %v", p, err)
		}
	})

	t.Run("bulk apply and the prod rule", func(t *testing.T) {
		on := api.ConfPolicy{Enabled: true, IntervalMin: 10}
		got, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-n", "db-p"}, Policy: on, Fields: []string{"enabled", "interval_min"}})
		if err != nil || len(got) != 2 || !got[0].Enabled || got[1].IntervalMin != 10 || got[1].KeepDays != 400 || got[0].UpdatedBy == "" {
			t.Fatalf("%+v %v", got, err)
		}
		if p, _ := ag.ConfPolicy(e.ctx); !p.Enabled || p.IntervalMin != 10 {
			t.Fatalf("agent view %+v", p)
		}
		bad := api.ConfPolicyApply{Hosts: []string{"db-n"}, Policy: api.ConfPolicy{IntervalMin: 99}, Fields: []string{"interval_min"}}
		if _, err := e.op.ApplyConfPolicy(e.ctx, bad); status(err) != http.StatusBadRequest {
			t.Fatalf("interval 99: %v", err)
		}
		bad.Fields = []string{"bogus"}
		if _, err := e.op.ApplyConfPolicy(e.ctx, bad); status(err) != http.StatusBadRequest {
			t.Fatalf("unknown field: %v", err)
		}

		// an operator in prod cannot turn it off there, and then nothing changes anywhere
		if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "tester", Env: api.EnvProd, Role: api.RoleOperator}); err != nil {
			t.Fatal(err)
		}
		off := api.ConfPolicyApply{Hosts: []string{"db-n", "db-p"}, Fields: []string{"enabled"}}
		if _, err := e.op.ApplyConfPolicy(e.ctx, off); status(err) != http.StatusForbidden {
			t.Fatalf("prod off as operator: %v", err)
		}
		if ps, _ := e.op.ListConfPolicies(e.ctx, "db-n"); len(ps) != 1 || !ps[0].Enabled {
			t.Fatalf("db-n changed: %+v", ps)
		}
		p := api.DefaultConfPolicy(api.EnvProd, "db-p")
		p.Enabled, p.Notify = true, api.ConfNotifyOff
		if _, err := e.op.PutConfPolicy(e.ctx, p); err != nil {
			t.Fatalf("operator keeps it on: %v", err)
		}
		if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "tester", Env: api.EnvProd, Role: api.RoleAdmin}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-n"}, Fields: []string{"enabled"}}); err != nil {
			t.Fatal(err)
		}
	})

	// db-n's agent: policy off now, one MySQL configuration file
	dir := t.TempDir()
	path := filepath.Join(dir, "my.cnf")
	if err := os.WriteFile(path, []byte("[mysqld]\nmax_connections = 151\n[client]\npassword = topsecret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var reportErr error
	w := &configwatch.Watcher{
		Files:     []configwatch.File{{Engine: api.EngineMySQL, Path: path}},
		Bucket:    func(context.Context) (*s3store.Store, error) { return bucket, nil },
		Env:       api.EnvDev,
		Host:      "db-n",
		StateFile: filepath.Join(dir, "config-watch.json"),
		Report:    func(ch api.ConfigChange) { reportErr = ag.PostConfigChange(e.ctx, ch) },
		Policy:    func() api.ConfPolicy { p, _ := ag.ConfPolicy(e.ctx); return p },
		Log:       logger(),
	}
	if w.Enabled() {
		t.Fatal("the policy is off")
	}

	var set api.ConfSet
	t.Run("a manual conf backup", func(t *testing.T) {
		if _, err := e.op.CreateConfBackup(e.ctx, "db-n", "  "); status(err) != http.StatusBadRequest {
			t.Fatalf("no note: %v", err)
		}
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-n", Type: "conf_backup", Params: json.RawMessage(`{"set_id":"x"}`)})
		if status(err) != http.StatusBadRequest {
			t.Fatalf("conf_backup through POST /v1/jobs: %v", err)
		}
		set, err = e.op.CreateConfBackup(e.ctx, "db-n", "before tuning")
		if err != nil || !strings.HasPrefix(set.ID, "cb-") || set.JobID == "" || set.CreatedBy == "" {
			t.Fatalf("%+v %v", set, err)
		}
		j, err := e.op.GetJob(e.ctx, set.JobID)
		var jp api.ConfBackupParams
		if err != nil || j.Job.Type != "conf_backup" || json.Unmarshal(j.Job.Params, &jp) != nil || jp.SetID != set.ID {
			t.Fatalf("job %+v %v", j, err)
		}
		// what the agent's conf_backup job does
		ref, ok, err := w.Snapshot(e.ctx, api.EngineMySQL, api.ConfManual, set.ID)
		if err != nil || !ok || reportErr != nil {
			t.Fatal(err, ok, reportErr)
		}
		got, err := e.op.GetConfBackup(e.ctx, set.ID)
		if err != nil || len(got.Copies) != 1 || got.Copies[0].Key != ref.Key || got.Copies[0].Kind != api.ConfManual || got.Copies[0].Path != path {
			t.Fatalf("%+v %v", got, err)
		}
		hist, err := e.op.ConfigHistory(e.ctx, opclientQuery("db-n"))
		if err != nil || len(hist) != 1 || hist[0].Kind != api.ConfManual || hist[0].SetID != set.ID {
			t.Fatalf("history %+v %v", hist, err)
		}
		if list, _ := e.op.ListConfBackups(e.ctx, "db-n", false); len(list) != 1 || len(list[0].Copies) != 1 {
			t.Fatalf("list %+v", list)
		}
		// a manual copy must name a manual conf backup of its own host
		bad := api.ConfigChange{Engine: api.EngineMySQL, Path: path, Change: api.ConfigCopied, Kind: api.ConfManual, SetID: "cb-nope",
			NewKey: "backups/dev/db-n/mysql/config/my.cnf/history/20261210T000000Z-00000000.json", DetectedAt: time.Now()}
		if err := ag.PostConfigChange(e.ctx, bad); err == nil || !strings.Contains(err.Error(), "no file backup") {
			t.Fatalf("unknown set: %v", err)
		}
	})

	var backupCopy configwatch.Ref
	t.Run("a backup on a server whose policy is off takes its own copy", func(t *testing.T) {
		var ok bool
		var err error
		backupCopy, ok, err = w.Snapshot(e.ctx, api.EngineMySQL, api.ConfBackup, "")
		if err != nil || !ok || reportErr != nil {
			t.Fatal(err, reportErr)
		}
		if snap := s3get(t, s3, backupCopy.Key); snap.Kind != api.ConfBackup || strings.Contains(snap.Content, "topsecret") {
			t.Fatalf("%+v", snap)
		}
		if n := len(e.alerts.all()); n != 0 {
			t.Fatalf("a copy is no news: %d alerts", n)
		}
	})

	t.Run("retention and deletion", func(t *testing.T) {
		st, err := e.srv.RetentionPass(e.ctx)
		if err != nil || st.ConfigObjects != 1 {
			t.Fatalf("%+v %v", st, err)
		}
		if _, ok := s3.Get("dba-backups", backupCopy.Key); ok {
			t.Fatal("a backup copy no backup names is kept")
		}
		got, _ := e.op.GetConfBackup(e.ctx, set.ID)
		key := got.Copies[0].Key
		if _, ok := s3.Get("dba-backups", key); !ok {
			t.Fatal("retention removed the copy of a live manual conf backup")
		}
		del, err := e.op.DeleteConfBackup(e.ctx, set.ID)
		if err != nil || del.DeletedAt == nil || del.DeletedBy == "" {
			t.Fatalf("%+v %v", del, err)
		}
		if _, ok := s3.Get("dba-backups", key); ok {
			t.Fatal("the deleted conf backup's copy is still there")
		}
		if _, err := e.op.DeleteConfBackup(e.ctx, set.ID); status(err) != http.StatusConflict {
			t.Fatalf("twice: %v", err)
		}
		if list, _ := e.op.ListConfBackups(e.ctx, "db-n", false); len(list) != 0 {
			t.Fatalf("live list %+v", list)
		}
		if list, _ := e.op.ListConfBackups(e.ctx, "db-n", true); len(list) != 1 || list[0].Copies[0].DeletedAt == nil {
			t.Fatalf("all %+v", list)
		}
	})
}

func s3get(t *testing.T, s3 *s3test.Server, key string) api.ConfigSnapshot {
	t.Helper()
	raw, ok := s3.Get("dba-backups", key)
	if !ok {
		t.Fatalf("%s is not in the bucket", key)
	}
	var s api.ConfigSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func opclientQuery(host string) opclient.ConfigQuery {
	return opclient.ConfigQuery{Host: host, Engine: api.EngineMySQL}
}

// TestConfBackupWeb renders the conf backup page's three tabs and the server card, and drives
// the manual conf backup and the policy form's API calls the way app.js does.
func TestConfBackupWeb(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	ag := e.enrolledClient(t, "db-w")
	if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)
	u, _ := url.Parse(base)
	w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "alice"), Path: "/"}})
	w.csrf = "screenshot-csrf-token-000000000000000000000"

	w.get("/config?tab=policy") // the old address of the policies: now the 백업정책 menu
	w.expect(200, "/policies?tab=file", "서버별 파일백업 정책")
	if !strings.Contains(w.body, `value="db-w"`) || !strings.Contains(w.body, "설정 안 함") {
		t.Fatalf("policy tab: %.2000s", w.body)
	}
	if code := w.api("POST", "/v1/conf-policies/apply", `{"hosts":["db-w"],"policy":{"enabled":true,"interval_min":15},"fields":["enabled","interval_min"]}`, true); code != 200 {
		t.Fatalf("apply %d %s", code, w.body)
	}
	w.get("/policies?tab=file&host=db-w")
	w.expect(200, "/policies", "15분")
	if !strings.Contains(w.body, `aria-current="page">파일백업</a>`) {
		t.Fatalf("the 파일백업 button: %.2000s", w.body)
	}

	w.get("/config?host=db-w")
	w.expect(200, "/config", "자동 파일백업 켬 · 15분마다")
	if !strings.Contains(w.body, `aria-current="page">전체</a>`) || strings.Contains(w.body, ">정책</a>") {
		t.Fatalf("the 파일백업 buttons: 전체 · 자동 · 수동: %.2000s", w.body)
	}
	w.get("/config?host=db-w&tab=auto")
	w.expect(200, "/config", `aria-current="page">자동</a>`)
	// no server: every server's files, not the first server's history (2026-12-29)
	w.get("/config")
	w.expect(200, "/config", `aria-current="page">모든 서버</a>`)
	if !strings.Contains(w.body, `href="/config?host=db-w&amp;engine=mysql"`) || strings.Contains(w.body, "자동 파일백업 켬") {
		t.Fatalf("all servers: %.3000s", w.body)
	}

	if code := w.api("POST", "/v1/conf/backups", `{"hostname":"db-w","note":"web before tuning"}`, true); code != 201 {
		t.Fatalf("conf backup %d %s", code, w.body)
	}
	w.get("/config?tab=manual")
	w.expect(200, "/config", "web before tuning")
	if !strings.Contains(w.body, "복사 중") || !strings.Contains(w.body, "data-conf-delete=") {
		t.Fatalf("manual tab: %.3000s", w.body)
	}

	w.get("/servers/db-w")
	w.expect(200, "/servers/db-w", "파일백업")
	if !strings.Contains(w.body, "1개 보관 중") {
		t.Fatalf("server card: %.3000s", w.body)
	}
}
