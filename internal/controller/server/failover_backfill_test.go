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

// TestFailoverBackfill: POST /v1/failover-backfills checks the pair and the tool, makes one
// failover_backfill on the new source with the old source as peer and the password sealed to
// its job key; --execute in prod needs admin and the new source's name.
func TestFailoverBackfill(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC)
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Default(), store: st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	keys := map[string]*jobkey.Key{}
	addAgent := func(id, host string, env api.Env, repl *api.Replication, tool bool) {
		k, _ := jobkey.Load(t.TempDir())
		keys[id] = k
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: env, EnrolledAt: clock, LastSeen: clock})
		in := api.Instance{Engine: api.EngineMySQL, Version: "2:8.4.13-1.DBA", Port: 3306, Active: true, Managed: true, Binlog: true, Replication: repl}
		inv := api.Inventory{Instances: []api.Instance{in}, JobKey: k.Recipient(), Packages: []api.InstalledPackage{{Name: "mysql", EVR: "2:8.4.13-1.DBA"}}}
		if tool {
			inv.Packages = append(inv.Packages, api.InstalledPackage{Name: "pt-binlog-backfill", EVR: "2:0.4.0-1.DBA"})
		}
		_ = st.SetInventory(ctx, id, inv, clock)
	}
	addAgent("a1", "db-stg-01", api.EnvStg, nil, false)
	addAgent("a2", "db-stg-02", api.EnvStg, nil, true)
	addAgent("a3", "db-stg-03", api.EnvStg, &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:3306"}, true)
	addAgent("p1", "db-prod-01", api.EnvProd, nil, false)
	addAgent("p2", "db-prod-02", api.EnvProd, nil, true)
	for _, e := range []api.Env{api.EnvStg, api.EnvProd} {
		_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: e, Role: api.RoleOperator})
	}
	call := func(dry bool, req api.FailoverBackfillRequest) (int, api.ReplicaPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		u := "/v1/failover-backfills"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
		w := httptest.NewRecorder()
		s.handleFailoverBackfill(w, r)
		var pl api.ReplicaPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	req := api.FailoverBackfillRequest{OldPrimary: "db-stg-01", NewPrimary: "db-stg-02"}
	if _, pl, body := call(true, req); pl.OK || !strings.Contains(body, "mysql.dba_repl") {
		t.Fatalf("no password: %s", body)
	}
	pw := strings.Repeat("Pw9", 10)
	if _, err := s.putSecret(ctx, "a1", api.ReplSecret, "op", pw); err != nil {
		t.Fatal(err)
	}
	if _, err := s.putSecret(ctx, "p1", api.ReplSecret, "op", pw); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		req  api.FailoverBackfillRequest
		want string
	}{
		{"same", api.FailoverBackfillRequest{OldPrimary: "db-stg-01", NewPrimary: "db-stg-01"}, "서로 다르게"},
		{"no tool", api.FailoverBackfillRequest{OldPrimary: "db-stg-02", NewPrimary: "db-stg-01"}, "pt-binlog-backfill 가 없습니다"},
		{"still a replica", api.FailoverBackfillRequest{OldPrimary: "db-stg-01", NewPrimary: "db-stg-03"}, "아직 replica"},
		{"env", api.FailoverBackfillRequest{OldPrimary: "db-prod-01", NewPrimary: "db-stg-02"}, "환경이 다릅니다"},
		{"bad table", api.FailoverBackfillRequest{OldPrimary: "db-stg-01", NewPrimary: "db-stg-02", Include: []string{"a.b.c"}}, "스키마"},
	} {
		if _, pl, body := call(true, tc.req); pl.OK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	// check only: operator, one job on the new source
	req.Include = []string{"shop.orders"}
	code, pl, body := call(false, req)
	if code != http.StatusCreated || len(pl.Jobs) != 1 {
		t.Fatalf("create: %d %s", code, body)
	}
	j, err := st.GetJob(ctx, pl.Jobs[0].ID)
	if err != nil || j.Type != policy.JobFailoverBackfill || j.AgentID != "a2" {
		t.Fatalf("job %+v %v", j, err)
	}
	var p api.FailoverBackfillParams
	_ = json.Unmarshal(j.Params, &p)
	if p.Peer != "db-stg-01:3306" || p.Execute || len(p.Include) != 1 || strings.Contains(string(j.Params), pw) {
		t.Errorf("params %s", j.Params)
	}
	if got, err := keys["a2"].Open(p.Password); err != nil || string(got) != pw {
		t.Errorf("sealed password: %q %v", got, err)
	}
	// the old source's vault gave the password: the new one has it too now
	if _, err := st.GetSecret(ctx, "a2", api.ReplSecret, 0); err != nil {
		t.Errorf("password not shared: %v", err)
	}
	// execute in prod: admin
	code, pl, body = call(true, api.FailoverBackfillRequest{OldPrimary: "db-prod-01", NewPrimary: "db-prod-02", Execute: true})
	if pl.OK || pl.Role != api.RoleAdmin || !pl.Confirm || !strings.Contains(body, "admin 권한이 필요") {
		t.Errorf("prod execute: %d %s", code, body)
	}
	if _, pl, body := call(true, api.FailoverBackfillRequest{OldPrimary: "db-prod-01", NewPrimary: "db-prod-02"}); !pl.OK || pl.Role != api.RoleOperator {
		t.Errorf("prod check only: %s", body)
	}
}
