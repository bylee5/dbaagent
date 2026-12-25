package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestCredentialTick: with credential.rotate_days set, an engine whose passwords are older
// gets one credential_rotate job in the next maintenance window; nothing when off, when a
// rotation is already waiting, or when the passwords are new (docs/credential-rotate.md 5).
func TestCredentialTick(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC) // 12:00 KST, outside 03:00-06:00
	cfg := config.Default()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	a := api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock}
	if err := st.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	inv := api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true}, {Engine: api.EngineMongoDB}}}
	if err := st.SetInventory(ctx, a.ID, inv, clock); err != nil {
		t.Fatal(err)
	}
	seal := func(int) (string, []byte, []byte, error) { return "k", []byte("w"), []byte("c"), nil }
	old := clock.Add(-100 * 24 * time.Hour)
	for _, acct := range []string{"exporter", "root", "dba_agent"} {
		if _, err := st.PutSecret(ctx, a.ID, api.CredentialSecret(api.EngineMySQL, acct), "agent:db-stg-01", old, seal); err != nil {
			t.Fatal(err)
		}
	}
	jobs := func() []api.Job {
		t.Helper()
		js, err := st.ListJobs(ctx, store.JobFilter{AgentID: a.ID})
		if err != nil {
			t.Fatal(err)
		}
		return js
	}

	s.credentialTick(ctx, clock)
	if n := len(jobs()); n != 0 {
		t.Fatalf("rotate_days off: %d jobs", n)
	}
	s.cfg.Credential.RotateDays = 90
	sts, _ := s.credentials(ctx, []api.Agent{{ID: a.ID, Hostname: a.Hostname, Env: a.Env, Inventory: &inv}})
	if len(sts) != 3 || sts[0].DueAt == nil || sts[0].Engine != api.EngineMySQL {
		t.Fatalf("credentials %+v", sts)
	}
	s.credentialTick(ctx, clock)
	s.credentialTick(ctx, clock.Add(time.Hour)) // once a day
	js := jobs()
	if len(js) != 1 || js[0].Type != policy.JobCredentialRotate || js[0].CreatedBy != credentialUser {
		t.Fatalf("jobs %+v", js)
	}
	var p api.CredentialRotateParams
	_ = json.Unmarshal(js[0].Params, &p)
	want := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC) // 12-11 03:00 KST
	if p.Engine != api.EngineMySQL || js[0].NotBefore == nil || !js[0].NotBefore.Equal(want) || js[0].NotAfter == nil {
		t.Fatalf("job %+v params %+v", js[0], p)
	}
	// the next day the job still waits: no second one
	s.credentialTick(ctx, clock.Add(25*time.Hour))
	if n := len(jobs()); n != 1 {
		t.Fatalf("second job while one waits: %d", n)
	}
	// new passwords are not due
	for _, acct := range []string{"exporter", "root", "dba_agent"} {
		_, _ = st.PutSecret(ctx, a.ID, api.CredentialSecret(api.EngineMySQL, acct), "agent:db-stg-01", clock, seal)
	}
	if _, err := st.UpdateJob(ctx, js[0].ID, store.JobUpdate{From: api.JobPending, To: api.JobCanceled, Time: clock}); err != nil {
		t.Fatal(err)
	}
	s.credentialTick(ctx, clock.Add(49*time.Hour))
	if n := len(jobs()); n != 1 {
		t.Fatalf("job for new passwords: %d", n)
	}
}
