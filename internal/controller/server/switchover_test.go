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

// TestSwitchover: POST /v1/switchovers checks the pair, makes demote, promote and
// replica_start in order, shares the replication password; a promote that fails before it
// leaves replication makes switchover_revert on the old source, one that fails after does not.
func TestSwitchover(t *testing.T) {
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
	addAgent := func(id, host string, repl *api.Replication) {
		k, _ := jobkey.Load(t.TempDir())
		keys[id] = k
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock})
		in := api.Instance{Engine: api.EngineMySQL, Version: "26.10.0.1-6.DBA", Port: 3306, Active: true, Managed: true, Binlog: true, Replication: repl}
		_ = st.SetInventory(ctx, id, api.Inventory{Instances: []api.Instance{in}, JobKey: k.Recipient()}, clock)
	}
	addAgent("a1", "db-stg-01", &api.Replication{Role: api.RolePrimary, Replicas: []string{"123:3306"}, LagSeconds: -1})
	addAgent("a2", "db-stg-02", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:3306", IO: "Yes", SQL: "Yes", LagSeconds: 0, ReadOnly: true})
	addAgent("a3", "db-stg-03", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:3306", IO: "Yes", SQL: "No", LagSeconds: 0})
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	call := func(dry bool, req api.SwitchoverRequest) (int, api.ReplicaPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		u := "/v1/switchovers"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
		w := httptest.NewRecorder()
		s.handleSwitchover(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	req := api.SwitchoverRequest{Primary: "db-stg-01", Replica: "db-stg-02"}
	if _, pl, body := call(true, req); pl.OK || !strings.Contains(body, "mysql.dba_repl") {
		t.Fatalf("no password: %s", body)
	}
	pw := strings.Repeat("Pw9", 10)
	if _, err := s.putSecret(ctx, "a1", api.ReplSecret, "op", pw); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		req  api.SwitchoverRequest
		want string
	}{
		{"reversed", api.SwitchoverRequest{Primary: "db-stg-02", Replica: "db-stg-01"}, "원본(primary)이 아닙니다"},
		{"sql stopped", api.SwitchoverRequest{Primary: "db-stg-01", Replica: "db-stg-03"}, "복제가 돌지 않습니다"},
		{"mongodb", api.SwitchoverRequest{Engine: api.EngineMongoDB, Primary: "db-stg-01", Replica: "db-stg-02"}, "MongoDB를 agent가 관리하지 않거나"},
	} {
		if _, pl, body := call(true, tc.req); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	code, pl, body := call(false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 3 {
		t.Fatalf("create: %d %s", code, body)
	}
	var js []api.Job
	for _, pj := range pl.Jobs {
		j, _ := st.GetJob(ctx, pj.ID)
		js = append(js, j)
	}
	if js[0].Type != policy.JobSwitchoverDemote || js[0].Hostname != "db-stg-01" ||
		js[1].Type != policy.JobSwitchoverPromote || js[1].Hostname != "db-stg-02" || js[1].After != js[0].ID ||
		js[2].Type != policy.JobReplicaStart || js[2].Hostname != "db-stg-01" || js[2].After != js[1].ID {
		t.Fatalf("jobs %+v", js)
	}
	var dp, pp api.SwitchoverParams
	var sp api.ReplicaStartParams
	_ = json.Unmarshal(js[0].Params, &dp)
	_ = json.Unmarshal(js[1].Params, &pp)
	_ = json.Unmarshal(js[2].Params, &sp)
	if dp.Peer != "db-stg-02:3306" || pp.Peer != "db-stg-01:3306" || sp.SourceHost != "db-stg-02" || sp.SourcePort != 3306 {
		t.Fatalf("params %+v %+v %+v", dp, pp, sp)
	}
	for id, sealed := range map[string]string{"a1": dp.Password, "a2": pp.Password} {
		if b, err := keys[id].Open(sealed); err != nil || string(b) != pw {
			t.Fatalf("%s password %q %v", id, b, err)
		}
	}
	if sv, err := s.openSecret(ctx, "a2", api.ReplSecret, 0); err != nil || sv.Value != pw {
		t.Fatalf("the new source has no copy: %+v %v", sv, err)
	}

	// the demote succeeded, the promote failed before leaving replication: a revert
	finish := func(j api.Job, state api.JobState, res any) api.Job {
		t.Helper()
		raw, _ := json.Marshal(res)
		path := []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning, state}
		if state == api.JobSucceeded {
			path = []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck, state}
		}
		for _, to := range path {
			cur, _ := st.GetJob(ctx, j.ID)
			if cur.State == to {
				continue
			}
			u := store.JobUpdate{From: cur.State, To: to, Time: clock}
			if to == state {
				u.Result, u.Message = raw, "test"
			}
			out, err := st.UpdateJob(ctx, j.ID, u)
			if err != nil {
				t.Fatalf("%s → %s: %v", cur.State, to, err)
			}
			j = out
		}
		return j
	}
	finish(js[0], api.JobSucceeded, api.SwitchoverResult{GTID: "uuid:1-10"})
	failed := finish(js[1], api.JobFailed, api.SwitchoverResult{GTID: "uuid:1-10"})
	s.switchoverEnded(ctx, failed)
	reverts := func() []api.Job {
		all, _ := st.ListJobs(ctx, store.JobFilter{AgentID: "a1"})
		var out []api.Job
		for _, j := range all {
			if j.Type == policy.JobSwitchoverRevert {
				out = append(out, j)
			}
		}
		return out
	}
	rv := reverts()
	if len(rv) != 1 || rv[0].Hostname != "db-stg-01" {
		t.Fatalf("reverts %+v", rv)
	}
	var rp api.SwitchoverParams
	_ = json.Unmarshal(rv[0].Params, &rp)
	if b, err := keys["a1"].Open(rp.Password); err != nil || string(b) != pw || rp.Peer != "db-stg-02:3306" {
		t.Fatalf("revert params %+v %v", rp, err)
	}
	// promoted, then failed: no revert
	failed.Result, _ = json.Marshal(api.SwitchoverResult{Promoted: true})
	s.switchoverEnded(ctx, failed)
	if n := len(reverts()); n != 1 {
		t.Fatalf("a revert after the promote: %d", n)
	}
}
