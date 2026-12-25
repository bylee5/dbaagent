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

// TestRollingUpgrade: POST /v1/rolling-upgrades checks the pair and the major path and makes
// major_upgrade (replica), demote, promote, major_upgrade (old source), replica_start in order.
func TestRollingUpgrade(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Default(), store: st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	addAgent := func(id, host, version string, repl *api.Replication) {
		k, _ := jobkey.Load(t.TempDir())
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock})
		in := api.Instance{Engine: api.EngineMySQL, Version: version, Port: 3306, Active: true, Managed: true, Binlog: true, Replication: repl}
		_ = st.SetInventory(ctx, id, api.Inventory{Instances: []api.Instance{in}, JobKey: k.Recipient()}, clock)
	}
	addAgent("a1", "db-stg-01", "2:9.7.4.1-8.DBA", &api.Replication{Role: api.RolePrimary, Replicas: []string{"db-stg-02:3306"}, LagSeconds: -1})
	addAgent("a2", "db-stg-02", "2:9.7.4.1-8.DBA", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:3306", IO: "Yes", SQL: "Yes", ReadOnly: true})
	addAgent("a3", "db-stg-03", "2:26.10.0.1-6.DBA", &api.Replication{Role: api.RolePrimary, Replicas: []string{"db-stg-04:3306"}, LagSeconds: -1})
	addAgent("a4", "db-stg-04", "2:9.7.4.1-8.DBA", &api.Replication{Role: api.RoleReplica, Source: "db-stg-03:3306", IO: "Yes", SQL: "Yes", ReadOnly: true})
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	if _, err := s.putSecret(ctx, "a1", api.ReplSecret, "op", strings.Repeat("Pw9", 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.putSecret(ctx, "a3", api.ReplSecret, "op", strings.Repeat("Pw8", 10)); err != nil {
		t.Fatal(err)
	}
	call := func(dry bool, req api.RollingUpgradeRequest) (int, api.ReplicaPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		u := "/v1/rolling-upgrades"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
		w := httptest.NewRecorder()
		s.handleRollingUpgrade(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	for _, tc := range []struct {
		name string
		req  api.RollingUpgradeRequest
		want string
	}{
		{"no repo", api.RollingUpgradeRequest{Primary: "db-stg-01", Replica: "db-stg-02"}, "--repo"},
		{"not a path", api.RollingUpgradeRequest{Primary: "db-stg-01", Replica: "db-stg-02", Repo: "mysql84"}, "not an upgrade path"},
		{"other majors", api.RollingUpgradeRequest{Primary: "db-stg-03", Replica: "db-stg-04", Repo: "mysql2610"}, "같은 메이저"},
		{"reversed", api.RollingUpgradeRequest{Primary: "db-stg-02", Replica: "db-stg-01", Repo: "mysql2610"}, "원본(primary)이 아닙니다"},
		{"mongodb", api.RollingUpgradeRequest{Engine: api.EngineMongoDB, Primary: "db-stg-01", Replica: "db-stg-02", Repo: "mongodb90"}, "MongoDB를 agent가 관리하지 않거나"},
	} {
		if _, pl, body := call(true, tc.req); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	req := api.RollingUpgradeRequest{Primary: "db-stg-01", Replica: "db-stg-02", Repo: "mysql2610"}
	code, pl, body := call(true, req)
	if code != http.StatusOK || !pl.OK || len(pl.Jobs) != 0 || !strings.Contains(body, "원본 호스트 이름 확인 필요") ||
		strings.Count(body, "실행 가능") != 1 {
		t.Fatalf("dry run: %d %s", code, body)
	}
	if code, _, body := call(false, req); code != http.StatusPreconditionRequired || !pl.Confirm {
		t.Fatalf("no confirm: %d %s", code, body)
	}
	req.Confirm = "db-stg-01"
	code, pl, body = call(false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 5 {
		t.Fatalf("create: %d %s", code, body)
	}
	want := []struct{ typ, agent string }{
		{policy.JobMajorUpgrade, "a2"}, {policy.JobSwitchoverDemote, "a1"}, {policy.JobSwitchoverPromote, "a2"},
		{policy.JobMajorUpgrade, "a1"}, {policy.JobReplicaStart, "a1"},
	}
	prev := ""
	for i, w := range want {
		j, err := st.GetJob(ctx, pl.Jobs[i].ID)
		if err != nil || j.Type != w.typ || j.AgentID != w.agent || j.After != prev || j.State != api.JobPending {
			t.Fatalf("job %d: %+v %v", i, j, err)
		}
		prev = j.ID
		if j.Type == policy.JobMajorUpgrade {
			var mp api.MajorParams
			if err := json.Unmarshal(j.Params, &mp); err != nil || mp.Repo != "mysql2610" || mp.Program != api.EngineMySQL {
				t.Fatalf("major params: %s", j.Params)
			}
		}
	}
	// the promote's after is the demote, as switchoverEnded expects
	pj, _ := st.GetJob(ctx, pl.Jobs[2].ID)
	if pj.After != pl.Jobs[1].ID {
		t.Fatalf("promote after %s", pj.After)
	}
}

// TestMongoRollingUpgrade: the replica set's secondaries go first (the named one first of
// all), then rs_stepdown to it, then the old primary (docs/ha.md 7.6).
func TestMongoRollingUpgrade(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	s := &Server{cfg: config.Default(), store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	members := []api.ReplMember{
		{Name: "db-dev-01:27017", State: "PRIMARY", Healthy: true},
		{Name: "db-dev-02:27017", State: "SECONDARY", Healthy: true},
		{Name: "db-dev-03:27017", State: "SECONDARY", Healthy: true},
	}
	addAgent := func(id, host, version, role string) {
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: api.EnvDev, EnrolledAt: clock, LastSeen: clock})
		r := &api.Replication{Role: role, SetName: "rs0", LagSeconds: -1}
		if role == api.RolePrimary {
			r.Members = members
		}
		in := api.Instance{Engine: api.EngineMongoDB, Version: version, Port: 27017, Active: true, Managed: true, Replication: r}
		_ = st.SetInventory(ctx, id, api.Inventory{Instances: []api.Instance{in}}, clock)
	}
	addAgent("m1", "db-dev-01", "8.3.16-1.DBA", api.RolePrimary)
	addAgent("m2", "db-dev-02", "8.3.16-1.DBA", api.RoleReplica)
	addAgent("m3", "db-dev-03", "8.3.16-1.DBA", api.RoleReplica)
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvDev, Role: api.RoleOperator})
	call := func(dry bool, req api.RollingUpgradeRequest) (int, api.ReplicaPlan, string) {
		t.Helper()
		req.Engine = api.EngineMongoDB
		b, _ := json.Marshal(req)
		u := "/v1/rolling-upgrades"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
		w := httptest.NewRecorder()
		s.handleRollingUpgrade(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	for _, tc := range []struct {
		name string
		req  api.RollingUpgradeRequest
		want string
	}{
		{"no repo", api.RollingUpgradeRequest{Primary: "db-dev-01", Replica: "db-dev-03"}, "--repo"},
		{"skips a major", api.RollingUpgradeRequest{Primary: "db-dev-01", Replica: "db-dev-03", Repo: "mongodb100"}, "not an upgrade path"},
		{"not primary", api.RollingUpgradeRequest{Primary: "db-dev-02", Replica: "db-dev-03", Repo: "mongodb90"}, "PRIMARY가 아닙니다"},
	} {
		if _, pl, body := call(true, tc.req); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	// a member the agents do not manage stops the plan
	members = append(members, api.ReplMember{Name: "db-dev-09:27017", State: "SECONDARY", Healthy: true})
	addAgent("m1", "db-dev-01", "8.3.16-1.DBA", api.RolePrimary)
	if _, pl, body := call(true, api.RollingUpgradeRequest{Primary: "db-dev-01", Replica: "db-dev-03", Repo: "mongodb90"}); pl.OK || !strings.Contains(body, "관리하지 않습니다") {
		t.Fatalf("unmanaged member: %s", body)
	}
	members = members[:3]
	addAgent("m1", "db-dev-01", "8.3.16-1.DBA", api.RolePrimary)
	req := api.RollingUpgradeRequest{Primary: "db-dev-01", Replica: "db-dev-03", Repo: "mongodb90"}
	code, pl, body := call(true, req)
	if code != http.StatusOK || !pl.OK || strings.Count(body, "실행 가능") != 1 || !strings.Contains(body, "[db-dev-03 db-dev-02 db-dev-01]") {
		t.Fatalf("dry run: %d %s", code, body)
	}
	if code, _, body := call(false, req); code != http.StatusPreconditionRequired {
		t.Fatalf("no confirm: %d %s", code, body)
	}
	req.Confirm = "db-dev-01"
	code, pl, body = call(false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 4 {
		t.Fatalf("create: %d %s", code, body)
	}
	want := []struct{ typ, agent string }{
		{policy.JobMajorUpgrade, "m3"}, {policy.JobMajorUpgrade, "m2"}, {policy.JobRSStepDown, "m1"}, {policy.JobMajorUpgrade, "m1"},
	}
	prev := ""
	for i, w := range want {
		j, err := st.GetJob(ctx, pl.Jobs[i].ID)
		if err != nil || j.Type != w.typ || j.AgentID != w.agent || j.After != prev || j.State != api.JobPending {
			t.Fatalf("job %d: %+v %v", i, j, err)
		}
		prev = j.ID
		switch j.Type {
		case policy.JobMajorUpgrade:
			var mp api.MajorParams
			if err := json.Unmarshal(j.Params, &mp); err != nil || mp.Repo != "mongodb90" || mp.Program != api.EngineMongoDB {
				t.Fatalf("major params: %s", j.Params)
			}
		case policy.JobRSStepDown:
			var sp api.RSStepDownParams
			if err := json.Unmarshal(j.Params, &sp); err != nil || sp.Target != "db-dev-03:27017" {
				t.Fatalf("stepdown params: %s", j.Params)
			}
		}
	}
}
