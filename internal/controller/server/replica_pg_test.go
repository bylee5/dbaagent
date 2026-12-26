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

type pgFixture struct {
	t     *testing.T
	ctx   context.Context
	st    store.Store
	s     *Server
	keys  map[string]*jobkey.Key
	clock time.Time
}

func newPGFixture(t *testing.T) *pgFixture {
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &pgFixture{t: t, ctx: context.Background(), st: store.NewMem(), keys: map[string]*jobkey.Key{},
		clock: time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)}
	f.s = &Server{cfg: config.Default(), store: f.st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return f.clock }, notify: newNotifier(), alerts: notify.Nop{}}
	_ = f.st.SetUserRole(f.ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	return f
}

func (f *pgFixture) agent(id, host, version string, repl *api.Replication) {
	k, err := jobkey.Load(f.t.TempDir())
	if err != nil {
		f.t.Fatal(err)
	}
	f.keys[id] = k
	_ = f.st.UpsertAgent(f.ctx, api.Agent{ID: id, Hostname: host, Env: api.EnvStg, EnrolledAt: f.clock, LastSeen: f.clock})
	in := api.Instance{Engine: api.EnginePostgreSQL, Version: version, Port: 5432, Active: true, Managed: true, Replication: repl}
	_ = f.st.SetInventory(f.ctx, id, api.Inventory{Instances: []api.Instance{in}, JobKey: k.Recipient()}, f.clock)
}

func (f *pgFixture) post(h http.HandlerFunc, u string, dry bool, req any) (int, api.ReplicaPlan, string) {
	f.t.Helper()
	b, _ := json.Marshal(req)
	if dry {
		u += "?dry_run=1"
	}
	r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
	r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(f.t, f.st, "op")}))
	w := httptest.NewRecorder()
	h(w, r)
	var pl api.ReplicaPlan
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	return w.Code, pl, w.Body.String()
}

func planErrors(pl api.ReplicaPlan) string {
	var out []string
	for _, c := range pl.Checks {
		if c.Level == checkError {
			out = append(out, c.Name+": "+c.Message)
		}
	}
	return strings.Join(out, "; ")
}

// TestCreatePGReplica: a PostgreSQL standby is repl_account on the source then replica_start
// on the standby, with the replication password in both vaults and the source's agent
// passwords sealed to the standby (docs/ha.md 6.3).
func TestCreatePGReplica(t *testing.T) {
	f := newPGFixture(t)
	f.agent("a1", "db-stg-01", "19.0-3.DBA", &api.Replication{Role: api.RoleStandalone})
	f.agent("a2", "db-stg-02", "19.1-1.DBA", &api.Replication{Role: api.RoleStandalone})
	f.agent("a3", "db-stg-03", "18.4-1.DBA", &api.Replication{Role: api.RoleStandalone})
	f.agent("a4", "db-stg-04", "19.0-3.DBA", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:5432"})
	h := f.s.handleCreateReplica
	pg := func(src, rep string) api.ReplicaRequest {
		return api.ReplicaRequest{Engine: api.EnginePostgreSQL, Source: src, Replica: rep}
	}
	for name, tc := range map[string]struct {
		req  api.ReplicaRequest
		want string
	}{
		"other major":  {pg("db-stg-01", "db-stg-03"), "같은 메이저"},
		"standby src":  {pg("db-stg-04", "db-stg-02"), "standby입니다"},
		"busy replica": {pg("db-stg-01", "db-stg-04"), "이미 복제"},
		"no secrets":   {pg("db-stg-01", "db-stg-02"), "postgresql.dba_agent"},
	} {
		if _, pl, body := f.post(h, "/v1/replicas", true, tc.req); pl.OK || !strings.Contains(planErrors(pl), tc.want) {
			t.Errorf("%s: ok=%v %q (%s)", name, pl.OK, planErrors(pl), body)
		}
	}
	for _, n := range pgAgentSecrets {
		if _, err := f.s.putSecret(f.ctx, "a1", n, "op", "pw-"+n); err != nil {
			t.Fatal(err)
		}
	}
	req := pg("db-stg-01", "db-stg-02")
	req.Restart = true
	code, pl, body := f.post(h, "/v1/replicas", true, req)
	if code != http.StatusOK || !pl.OK || pl.Role != api.RoleOperator || pl.Confirm {
		t.Fatalf("plan: %d %s", code, body)
	}
	code, pl, body = f.post(h, "/v1/replicas", false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 2 {
		t.Fatalf("create: %d %s", code, body)
	}
	if pl.Jobs[0].Type != policy.JobReplAccount || pl.Jobs[0].Hostname != "db-stg-01" ||
		pl.Jobs[1].Type != policy.JobReplicaStart || pl.Jobs[1].Hostname != "db-stg-02" || pl.Jobs[1].After != pl.Jobs[0].ID {
		t.Fatalf("jobs: %+v", pl.Jobs)
	}
	j0, _ := f.st.GetJob(f.ctx, pl.Jobs[0].ID)
	j1, _ := f.st.GetJob(f.ctx, pl.Jobs[1].ID)
	var acct api.ReplAccountParams
	var start api.ReplicaStartParams
	_ = json.Unmarshal(j0.Params, &acct)
	_ = json.Unmarshal(j1.Params, &start)
	if acct.Engine != api.EnginePostgreSQL || acct.Replica != "db-stg-02" || !acct.Restart {
		t.Fatalf("repl_account: %+v", acct)
	}
	if start.SourceHost != "db-stg-01" || start.SourcePort != 5432 || start.Rejoin {
		t.Fatalf("replica_start: %+v", start)
	}
	p1, err1 := f.keys["a1"].Open(acct.Password)
	p2, err2 := f.keys["a2"].Open(start.Password)
	if err1 != nil || err2 != nil || string(p1) != string(p2) || len(p1) != 32 {
		t.Fatalf("passwords: %v %v", err1, err2)
	}
	sb, err := f.keys["a2"].Open(start.Secrets)
	var sec api.RSJoinSecrets
	if err != nil || json.Unmarshal(sb, &sec) != nil || sec.Passwords["dba_agent"] != "pw-postgresql.dba_agent" || sec.Passwords["dba_exporter"] != "pw-postgresql.dba_exporter" {
		t.Fatalf("secrets: %s %v", sb, err)
	}
	for _, id := range []string{"a1", "a2"} {
		sv, err := f.s.openSecret(f.ctx, id, api.PGReplSecret, 0)
		if err != nil || sv.Value != string(p1) {
			t.Fatalf("%s vault: %v", id, err)
		}
	}
}

// TestPGSwitchover: demote, promote and a rejoin replica_start, each after the one before
// (docs/ha.md 7.4); a failed promote reverts with engine postgresql.
func TestPGSwitchover(t *testing.T) {
	f := newPGFixture(t)
	f.agent("a1", "db-stg-01", "19.0-3.DBA", &api.Replication{Role: api.RolePrimary, Replicas: []string{"10.0.0.2 db-stg-02 streaming"}, LagSeconds: -1})
	f.agent("a2", "db-stg-02", "19.0-3.DBA", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:5432", IO: "Yes", SQL: "Yes", ReadOnly: true})
	f.agent("a3", "db-stg-03", "19.0-3.DBA", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:5432", IO: "No", SQL: "Yes"})
	h := f.s.handleSwitchover
	req := api.SwitchoverRequest{Engine: api.EnginePostgreSQL, Primary: "db-stg-01", Replica: "db-stg-02"}
	if _, pl, body := f.post(h, "/v1/switchovers", true, req); pl.OK || !strings.Contains(body, "postgresql.dba_repl") {
		t.Fatalf("no password: %s", body)
	}
	pw := strings.Repeat("Pw9", 10)
	if _, err := f.s.putSecret(f.ctx, "a1", api.PGReplSecret, "op", pw); err != nil {
		t.Fatal(err)
	}
	other := api.SwitchoverRequest{Engine: api.EnginePostgreSQL, Primary: "db-stg-01", Replica: "db-stg-03"}
	if _, pl, _ := f.post(h, "/v1/switchovers", true, other); pl.OK || !strings.Contains(planErrors(pl), "db-stg-03 가 아닙니다") {
		t.Fatalf("other standby: %q", planErrors(pl))
	}
	code, pl, body := f.post(h, "/v1/switchovers", false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 3 {
		t.Fatalf("create: %d %s", code, body)
	}
	want := []struct{ typ, host string }{{policy.JobSwitchoverDemote, "db-stg-01"}, {policy.JobSwitchoverPromote, "db-stg-02"}, {policy.JobReplicaStart, "db-stg-01"}}
	for i, w := range want {
		if pl.Jobs[i].Type != w.typ || pl.Jobs[i].Hostname != w.host || (i > 0 && pl.Jobs[i].After != pl.Jobs[i-1].ID) {
			t.Fatalf("job %d: %+v", i, pl.Jobs[i])
		}
	}
	j2, _ := f.st.GetJob(f.ctx, pl.Jobs[2].ID)
	var start api.ReplicaStartParams
	_ = json.Unmarshal(j2.Params, &start)
	if !start.Rejoin || start.SourceHost != "db-stg-02" || start.Engine != api.EnginePostgreSQL {
		t.Fatalf("rejoin: %+v", start)
	}
	if _, err := f.s.openSecret(f.ctx, "a2", api.PGReplSecret, 0); err != nil {
		t.Fatalf("password copied to the standby's vault: %v", err)
	}

	// the demote succeeded, the promote failed before promoting: a revert on the old source
	finish := func(id string, state api.JobState, res any) api.Job {
		t.Helper()
		raw, _ := json.Marshal(res)
		path := []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning, state}
		if state == api.JobSucceeded {
			path = []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck, state}
		}
		var j api.Job
		for _, to := range path {
			cur, _ := f.st.GetJob(f.ctx, id)
			u := store.JobUpdate{From: cur.State, To: to, Time: f.clock}
			if to == state {
				u.Result, u.Message = raw, "test"
			}
			out, err := f.st.UpdateJob(f.ctx, id, u)
			if err != nil {
				t.Fatalf("%s → %s: %v", cur.State, to, err)
			}
			j = out
		}
		return j
	}
	finish(pl.Jobs[0].ID, api.JobSucceeded, api.SwitchoverResult{LSN: "0/3000028"})
	promote := finish(pl.Jobs[1].ID, api.JobFailed, api.SwitchoverResult{})
	f.s.switchoverEnded(f.ctx, promote)
	jobs, _ := f.st.ListJobs(f.ctx, store.JobFilter{AgentID: "a1"})
	var revert *api.Job
	for i := range jobs {
		if jobs[i].Type == policy.JobSwitchoverRevert {
			revert = &jobs[i]
		}
	}
	if revert == nil {
		t.Fatal("no revert")
	}
	var rp api.SwitchoverParams
	_ = json.Unmarshal(revert.Params, &rp)
	if rp.Engine != api.EnginePostgreSQL || rp.Peer != "db-stg-02:5432" {
		t.Fatalf("revert params: %+v", rp)
	}
}
