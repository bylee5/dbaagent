package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestRSStepDownAndRemove: a MongoDB switchover makes rs_stepdown on the PRIMARY for a healthy
// SECONDARY; a removal makes rs_member_remove and refuses the PRIMARY itself.
func TestRSStepDownAndRemove(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	s := &Server{cfg: config.Default(), store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	set := []api.ReplMember{
		{Name: "db-prod-01:27017", State: "PRIMARY", Healthy: true, Self: true},
		{Name: "db-prod-02:27017", State: "SECONDARY", Healthy: true, LagSeconds: 1},
		{Name: "db-prod-03:27017", State: "SECONDARY", Healthy: true, LagSeconds: 300},
		{Name: "db-prod-04:27017", State: "STARTUP2", Healthy: true, LagSeconds: -1},
	}
	add := func(id, host, role string) {
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: api.EnvProd, EnrolledAt: clock, LastSeen: clock})
		in := api.Instance{Engine: api.EngineMongoDB, Version: "9.0.8-1.el9", Port: 27017, Active: true, Managed: true,
			Replication: &api.Replication{Role: role, SetName: "rs0", Members: set}}
		_ = st.SetInventory(ctx, id, api.Inventory{Instances: []api.Instance{in}}, clock)
	}
	add("p1", "db-prod-01", api.RolePrimary)
	add("p2", "db-prod-02", api.RoleReplica)
	add("p3", "db-prod-03", api.RoleReplica)
	add("p4", "db-prod-04", api.RoleReplica)
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvProd, Role: api.RoleOperator})
	_ = st.SetUserRole(ctx, api.UserRole{User: "boss", Env: api.EnvProd, Role: api.RoleAdmin})
	do := func(user string, h http.HandlerFunc, path string, dry bool, req any) (int, api.ReplicaPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		if dry {
			path += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: user, Roles: mustRoles(t, st, user)}))
		w := httptest.NewRecorder()
		h(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	sw := func(user string, dry bool, pri, rep, confirm string) (int, api.ReplicaPlan, string) {
		return do(user, s.handleSwitchover, "/v1/switchovers", dry,
			api.SwitchoverRequest{Engine: api.EngineMongoDB, Primary: pri, Replica: rep, Confirm: confirm})
	}
	for _, tc := range []struct{ name, pri, rep, want string }{
		{"not primary", "db-prod-02", "db-prod-01", "PRIMARY가 아닙니다"},
		{"lag", "db-prod-01", "db-prod-03", "지연이 300초"},
		{"syncing", "db-prod-01", "db-prod-04", "STARTUP2"},
	} {
		if _, pl, body := sw("boss", true, tc.pri, tc.rep, ""); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	if _, pl, body := sw("op", true, "db-prod-01", "db-prod-02", ""); pl.OK || !strings.Contains(body, "admin 권한") {
		t.Fatalf("operator in prod: %s", body)
	}
	if code, _, body := sw("boss", false, "db-prod-01", "db-prod-02", ""); code != http.StatusPreconditionRequired {
		t.Fatalf("no confirm: %d %s", code, body)
	}
	code, pl, body := sw("boss", false, "db-prod-01", "db-prod-02", "db-prod-01")
	if code != http.StatusCreated || len(pl.Jobs) != 1 || pl.Jobs[0].Type != policy.JobRSStepDown || pl.Jobs[0].AgentID != "p1" {
		t.Fatalf("switchover: %d %s", code, body)
	}
	j, _ := st.GetJob(ctx, pl.Jobs[0].ID)
	var sp api.RSStepDownParams
	if err := json.Unmarshal(j.Params, &sp); err != nil || sp.Target != "db-prod-02:27017" {
		t.Fatalf("params: %s", j.Params)
	}

	rm := func(dry bool, pri, member, confirm string) (int, api.ReplicaPlan, string) {
		return do("boss", s.handleRemoveMember, "/v1/replicas/remove", dry,
			api.ReplicaRemoveRequest{Primary: pri, Member: member, Confirm: confirm})
	}
	for _, tc := range []struct{ name, pri, member, want string }{
		{"primary", "db-prod-01", "db-prod-01:27017", "먼저 다른 멤버로 전환"},
		{"unknown", "db-prod-01", "db-prod-09:27017", "멤버가 아닙니다"},
		{"not primary", "db-prod-02", "db-prod-03:27017", "PRIMARY가 아닙니다"},
	} {
		if _, pl, body := rm(true, tc.pri, tc.member, ""); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("remove %s: %s", tc.name, body)
		}
	}
	if _, pl, body := rm(true, "db-prod-01", "db-prod-04:27017", ""); !pl.OK || !strings.Contains(body, "등록을 해제") {
		t.Fatalf("remove plan: %s", body)
	}
	code, pl, body = rm(false, "db-prod-01", "db-prod-04:27017", "db-prod-01")
	if code != http.StatusCreated || len(pl.Jobs) != 1 || pl.Jobs[0].Type != policy.JobRSMemberRemove {
		t.Fatalf("remove: %d %s", code, body)
	}
}
