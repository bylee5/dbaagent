package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/vault"
)

// TestCreateReplica: POST /v1/replicas checks both servers and the backup, then makes
// repl_account, restore and replica_start in that order, each after the one before, with the
// source's replication password sealed to each agent's job key (docs/ha.md 6).
func TestCreateReplica(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Default(), store: st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	keys := map[string]*jobkey.Key{}
	addAgent := func(id, host string, env api.Env, version string, inst func(*api.Instance)) {
		k, err := jobkey.Load(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		keys[id] = k
		if err := st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: env, EnrolledAt: clock, LastSeen: clock}); err != nil {
			t.Fatal(err)
		}
		in := api.Instance{Engine: api.EngineMySQL, Version: version, Port: 3306, Active: true, Managed: true, Binlog: true,
			Replication: &api.Replication{Role: api.RoleStandalone}}
		if inst != nil {
			inst(&in)
		}
		inv := api.Inventory{Instances: []api.Instance{in}, JobKey: k.Recipient()}
		if err := st.SetInventory(ctx, id, inv, clock); err != nil {
			t.Fatal(err)
		}
	}
	addAgent("a1", "db-stg-01", api.EnvStg, "9.7.0-1.el9", nil)
	addAgent("a2", "db-stg-02", api.EnvStg, "9.7.1-1.el9", nil)
	addAgent("a3", "db-dev-01", api.EnvDev, "9.7.0-1.el9", nil)
	addAgent("a4", "db-stg-03", api.EnvStg, "8.4.3-1.el9", nil)
	addAgent("a5", "db-stg-04", api.EnvStg, "9.7.0-1.el9", func(i *api.Instance) { i.Replication.Role = api.RoleReplica })
	m := api.Manifest{BackupID: "b1", Engine: api.EngineMySQL, Hostname: "db-stg-01", Env: api.EnvStg, Consistent: true,
		ServerVersion: "9.7.0", StartedAt: clock.Add(-time.Hour), FinishedAt: clock.Add(-50 * time.Minute),
		Position: api.BackupPosition{ServerUUID: "uuid-src"}}
	if err := st.PutBackup(ctx, api.Backup{ID: "b1", AgentID: "a1", Manifest: m, Status: api.BackupOK}); err != nil {
		t.Fatal(err)
	}
	for _, env := range allEnvs {
		_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: env, Role: api.RoleOperator})
	}
	call := func(dry bool, req api.ReplicaRequest) (int, api.ReplicaPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		u := "/v1/replicas"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
		w := httptest.NewRecorder()
		s.handleCreateReplica(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	errorsOf := func(pl api.ReplicaPlan) string {
		var out []string
		for _, c := range pl.Checks {
			if c.Level == checkError {
				out = append(out, c.Name+": "+c.Message)
			}
		}
		return strings.Join(out, "; ")
	}

	for _, tc := range []struct {
		name string
		req  api.ReplicaRequest
		want string
	}{
		{"same host", api.ReplicaRequest{Source: "db-stg-01", Replica: "db-stg-01"}, "hosts"},
		{"other env", api.ReplicaRequest{Source: "db-stg-01", Replica: "db-dev-01"}, "env"},
		{"other major", api.ReplicaRequest{Source: "db-stg-01", Replica: "db-stg-03"}, "메이저"},
		{"already replica", api.ReplicaRequest{Source: "db-stg-01", Replica: "db-stg-04"}, "이미 복제"},
		{"postgresql", api.ReplicaRequest{Engine: api.EnginePostgreSQL, Source: "db-stg-01", Replica: "db-stg-02"}, "PostgreSQL을 agent가 관리하지 않습니다"},
		{"mongodb not there", api.ReplicaRequest{Engine: api.EngineMongoDB, Source: "db-stg-01", Replica: "db-stg-02"}, "MongoDB를 agent가 관리하지 않습니다"},
		{"no backup", api.ReplicaRequest{Source: "db-stg-02", Replica: "db-stg-01"}, "쓸 수 있는 DB백업이 없습니다"},
		{"other host's backup", api.ReplicaRequest{Source: "db-stg-02", Replica: "db-stg-01", BackupID: "b1"}, "의 것입니다"},
	} {
		code, pl, body := call(true, tc.req)
		if code != http.StatusOK || pl.OK || !strings.Contains(errorsOf(pl), tc.want) {
			t.Errorf("%s: %d ok=%v errors=%q (%s)", tc.name, code, pl.OK, errorsOf(pl), body)
		}
	}
	if code, _, _ := call(false, api.ReplicaRequest{Source: "db-stg-01", Replica: "db-stg-01"}); code != http.StatusBadRequest {
		t.Errorf("a failed plan without dry_run: %d", code)
	}

	req := api.ReplicaRequest{Source: "db-stg-01", Replica: "db-stg-02"}
	code, pl, body := call(true, req)
	if code != http.StatusOK || !pl.OK || pl.Backup == nil || pl.Backup.ID != "b1" || pl.Role != api.RoleOperator || pl.Confirm || len(pl.Jobs) != 0 {
		t.Fatalf("dry run: %d %s", code, body)
	}
	if js, _ := st.ListJobs(ctx, store.JobFilter{}); len(js) != 0 {
		t.Fatalf("dry run made %d jobs", len(js))
	}
	code, pl, body = call(false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 3 {
		t.Fatalf("create: %d %s", code, body)
	}
	if strings.Contains(body, "BEGIN AGE") {
		t.Errorf("the response carries a sealed password: %s", body)
	}
	var jobs []api.Job
	for _, pj := range pl.Jobs {
		j, err := st.GetJob(ctx, pj.ID)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	if jobs[0].Type != policy.JobReplAccount || jobs[0].Hostname != "db-stg-01" || jobs[0].After != "" ||
		jobs[1].Type != policy.JobRestore || jobs[1].Hostname != "db-stg-02" || jobs[1].After != jobs[0].ID ||
		jobs[2].Type != policy.JobReplicaStart || jobs[2].Hostname != "db-stg-02" || jobs[2].After != jobs[1].ID {
		t.Fatalf("jobs %+v", jobs)
	}
	var ap api.ReplAccountParams
	var sp api.ReplicaStartParams
	var rp api.RestoreParams
	_ = json.Unmarshal(jobs[0].Params, &ap)
	_ = json.Unmarshal(jobs[1].Params, &rp)
	_ = json.Unmarshal(jobs[2].Params, &sp)
	if rp.Mode != api.RestoreNewHost || rp.BackupID != "b1" || rp.SourceHost != "db-stg-01" {
		t.Errorf("restore params %+v", rp)
	}
	if sp.SourceHost != "db-stg-01" || sp.SourcePort != 3306 || sp.SourceUUID != "uuid-src" || ap.Replica != "db-stg-02" {
		t.Errorf("params %+v %+v", ap, sp)
	}
	pw1, err := keys["a1"].Open(ap.Password)
	if err != nil {
		t.Fatal(err)
	}
	pw2, err := keys["a2"].Open(sp.Password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys["a2"].Open(ap.Password); err == nil {
		t.Error("the replica opened the source's sealed password")
	}
	sv, err := s.openSecret(ctx, "a1", api.ReplSecret, 0)
	if err != nil || string(pw1) != sv.Value || string(pw2) != sv.Value || len(sv.Value) != 32 {
		t.Fatalf("password %q %q vault %q %v", pw1, pw2, sv.Value, err)
	}

	// a second replica reuses the password; the restore job is not claimed before repl_account ends
	if j, err := st.ClaimNextJob(ctx, "a2", clock); err != nil || j != nil {
		t.Fatalf("the replica claimed %+v before repl_account ended (%v)", j, err)
	}
	if _, err := s.replPassword(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01"}, "op", api.ReplSecret); err != nil {
		t.Fatal(err)
	}
	if sv2, _ := s.openSecret(ctx, "a1", api.ReplSecret, 0); sv2.Version != sv.Version {
		t.Errorf("the password was made again: v%d → v%d", sv.Version, sv2.Version)
	}

	// prod: admin and the replica's name
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvProd, Role: api.RoleAdmin})
	addAgent("p1", "db-prod-01", api.EnvProd, "9.7.0-1.el9", nil)
	addAgent("p2", "db-prod-02", api.EnvProd, "9.7.0-1.el9", nil)
	pm := m
	pm.BackupID, pm.Hostname, pm.Env = "b2", "db-prod-01", api.EnvProd
	_ = st.PutBackup(ctx, api.Backup{ID: "b2", AgentID: "p1", Manifest: pm, Status: api.BackupOK})
	preq := api.ReplicaRequest{Source: "db-prod-01", Replica: "db-prod-02"}
	if code, pl, body := call(true, preq); code != http.StatusOK || !pl.OK || !pl.Confirm || pl.Role != api.RoleAdmin {
		t.Fatalf("prod plan: %d %s", code, body)
	}
	if code, _, body := call(false, preq); code != http.StatusPreconditionRequired {
		t.Fatalf("prod without confirm: %d %s", code, body)
	}
	preq.Confirm = "db-prod-02"
	if code, _, body := call(false, preq); code != http.StatusCreated {
		t.Fatalf("prod with confirm: %d %s", code, body)
	}

	// the jobs are not made through POST /v1/jobs
	if need, err := policy.ForJob(policy.JobReplicaStart, api.EnvProd, nil); err != nil || need.MinRole != api.RoleAdmin || !need.NeedConfirm {
		t.Errorf("policy %+v %v", need, err)
	}
}

func mustRoles(t *testing.T, st store.Store, user string) []api.UserRole {
	t.Helper()
	out, err := st.ListUserRoles(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestCreateMember: engine mongodb makes rs_join on the new member, then rs_member_add on the
// primary, with the primary's keyFile and account passwords sealed to the member (docs/ha.md 6.2).
func TestCreateMember(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Default(), store: st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	keys := map[string]*jobkey.Key{}
	addAgent := func(id, host, version string, repl *api.Replication) {
		k, _ := jobkey.Load(t.TempDir())
		keys[id] = k
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: api.EnvDev, EnrolledAt: clock, LastSeen: clock})
		in := api.Instance{Engine: api.EngineMongoDB, Version: version, Port: 27017, Active: true, Managed: true, Binlog: true, Replication: repl}
		_ = st.SetInventory(ctx, id, api.Inventory{Instances: []api.Instance{in}, JobKey: k.Recipient()}, clock)
	}
	single := func(host string) *api.Replication {
		return &api.Replication{Role: api.RoleStandalone, SetName: "rs0", Members: []api.ReplMember{{Name: host + ":27017", State: "PRIMARY", Self: true}}}
	}
	addAgent("m1", "db-dev-01", "8.3.16-1.el9", single("db-dev-01"))
	addAgent("m2", "db-dev-02", "8.3.17-1.el9", single("db-dev-02"))
	addAgent("m3", "db-dev-03", "9.0.1-1.el9", single("db-dev-03"))
	addAgent("m4", "db-dev-04", "8.3.16-1.el9", &api.Replication{Role: api.RoleReplica, SetName: "rs0"})
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvDev, Role: api.RoleOperator})
	call := func(dry bool, req api.ReplicaRequest) (int, api.ReplicaPlan, string) {
		t.Helper()
		req.Engine = api.EngineMongoDB
		b, _ := json.Marshal(req)
		u := "/v1/replicas"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
		w := httptest.NewRecorder()
		s.handleCreateReplica(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	put := func(name, value string) {
		if _, err := s.putSecret(ctx, "m1", name, "agent", value); err != nil {
			t.Fatal(err)
		}
	}
	if _, pl, body := call(true, api.ReplicaRequest{Source: "db-dev-01", Replica: "db-dev-02"}); pl.OK || !strings.Contains(body, "vault") {
		t.Fatalf("no secrets: %s", body)
	}
	put("mongodb.keyfile", strings.Repeat("K", 40))
	put("mongodb.dba_admin", strings.Repeat("a1", 16))
	put("mongodb.dba_backup", strings.Repeat("b2", 16))
	put("mongodb.dba_exporter", strings.Repeat("c3", 16))
	for _, tc := range []struct{ name, src, rep, want string }{
		{"other major", "db-dev-01", "db-dev-03", "메이저"},
		{"in a set", "db-dev-01", "db-dev-04", "이미 멤버가 여럿"},
		{"not primary", "db-dev-04", "db-dev-02", "PRIMARY가 아닙니다"},
	} {
		if _, pl, body := call(true, api.ReplicaRequest{Source: tc.src, Replica: tc.rep}); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	code, pl, body := call(true, api.ReplicaRequest{Source: "db-dev-01", Replica: "db-dev-02"})
	if code != http.StatusOK || !pl.OK || !strings.Contains(body, "짝수가 되지 않도록") || pl.Role != api.RoleOperator {
		t.Fatalf("plan: %d %s", code, body)
	}
	code, pl, body = call(false, api.ReplicaRequest{Source: "db-dev-01", Replica: "db-dev-02"})
	if code != http.StatusCreated || len(pl.Jobs) != 2 || strings.Contains(body, "BEGIN AGE") {
		t.Fatalf("create: %d %s", code, body)
	}
	j1, _ := st.GetJob(ctx, pl.Jobs[0].ID)
	j2, _ := st.GetJob(ctx, pl.Jobs[1].ID)
	if j1.Type != policy.JobRSJoin || j1.Hostname != "db-dev-02" || j2.Type != policy.JobRSMemberAdd || j2.Hostname != "db-dev-01" || j2.After != j1.ID {
		t.Fatalf("jobs %+v %+v", j1, j2)
	}
	var jp api.RSJoinParams
	var ap api.RSMemberAddParams
	_ = json.Unmarshal(j1.Params, &jp)
	_ = json.Unmarshal(j2.Params, &ap)
	if jp.SetName != "rs0" || jp.Primary != "db-dev-01:27017" || ap.Member != "db-dev-02:27017" {
		t.Fatalf("params %+v %+v", jp, ap)
	}
	raw, err := keys["m2"].Open(jp.Secrets)
	if err != nil {
		t.Fatal(err)
	}
	var sec api.RSJoinSecrets
	_ = json.Unmarshal(raw, &sec)
	if sec.KeyFile != strings.Repeat("K", 40) || sec.Passwords["dba_admin"] != strings.Repeat("a1", 16) || len(sec.Passwords) != 3 {
		t.Fatalf("secrets %+v", sec)
	}
	if _, err := keys["m1"].Open(jp.Secrets); err == nil {
		t.Error("the primary opened the member's secrets")
	}
}
