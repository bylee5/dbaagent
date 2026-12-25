package e2e

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
)

// TestMaskedRestore checks the controller side of masking (docs/masking.md): mask sets, and a
// prod backup restored on a stg server needing a mask set or no_mask.
func TestMaskedRestore(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	cfg := e.agentConfig(t, "db-stg-m", api.EnvStg)
	if err := client.Enroll(e.ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ag, err := client.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true, Active: true}}}); err != nil {
		t.Fatal(err)
	}

	set := api.MaskSet{Name: "app-users", Engine: api.EngineMySQL, Note: "회원",
		Rules: []api.MaskRule{{DB: "app", Table: "users", Column: "email", Method: api.MaskEmail},
			{DB: "app", Table: "users", Column: "name", Method: api.MaskFixed, Value: "홍길동"}}}
	if _, err := e.op.PutMaskSet(e.ctx, set); err != nil {
		t.Fatal(err)
	}
	bad := set
	bad.Name, bad.Rules = "bad", []api.MaskRule{{DB: "app", Table: "users", Column: "x;y", Method: api.MaskNull}}
	if _, err := e.op.PutMaskSet(e.ctx, bad); !isStatus(err, 400) {
		t.Fatalf("bad set: %v", err)
	}
	if got, err := e.op.GetMaskSet(e.ctx, "app-users"); err != nil || len(got.Rules) != 2 || got.UpdatedBy == "" {
		t.Fatalf("get %+v %v", got, err)
	}

	prod := api.RestoreParams{Engine: api.EngineMySQL, Mode: api.RestorePartial, BackupID: "b-prod-1", SourceHost: "db-prod-01",
		SourceEnv: api.EnvProd, Include: []string{"app"}}
	check := func(p api.RestoreParams) (level, msg string) {
		t.Helper()
		pl, err := e.op.RestorePlan(e.ctx, api.RestorePlanRequest{Hostname: "db-stg-m", Restore: p})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range pl.Checks {
			if c.Name == "mask" {
				return c.Level, c.Message
			}
		}
		return "", ""
	}
	if l, m := check(prod); l != "error" || !strings.Contains(m, "mask_set") {
		t.Fatalf("no mask: %s %s", l, m)
	}
	withSet := prod
	withSet.MaskSet = "app-users"
	if l, m := check(withSet); l != "ok" || !strings.Contains(m, "app-users(2개)") {
		t.Fatalf("mask set: %s %s", l, m)
	}
	noMask := prod
	noMask.NoMask = true
	if l, _ := check(noMask); l != "warn" {
		t.Fatalf("no_mask: %s", l)
	}
	wrong := prod
	wrong.MaskSet = "nope"
	if l, m := check(wrong); l != "error" || !strings.Contains(m, "does not exist") {
		t.Fatalf("unknown set: %s %s", l, m)
	}
	// a dev backup needs nothing
	dev := prod
	dev.SourceEnv, dev.SourceHost = api.EnvDev, "db-dev-01"
	if l, _ := check(dev); l != "" {
		t.Fatalf("dev source: %s", l)
	}

	// the job is refused before anything else, and rules cannot be passed by hand
	params, _ := json.Marshal(prod)
	if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-stg-m", Type: "restore", Params: params}); !isStatus(err, 400) ||
		!strings.Contains(err.Error(), "needs mask_set") {
		t.Fatalf("job without masking: %v", err)
	}
	hand := withSet
	hand.MaskSet, hand.Mask = "", set.Rules
	params, _ = json.Marshal(hand)
	if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-stg-m", Type: "restore", Params: params}); !isStatus(err, 400) ||
		!strings.Contains(err.Error(), "filled from mask_set") {
		t.Fatalf("rules by hand: %v", err)
	}

	// the restore page offers the sets
	if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvStg, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)
	u, _ := url.Parse(base)
	w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "alice"), Path: "/"}})
	w.get("/restore")
	w.expect(200, "/restore", "마스킹 규칙")
	if !strings.Contains(w.body, "app-users (mysql, 규칙 2개)") {
		t.Error("restore page lacks the mask set")
	}

	if err := e.op.DeleteMaskSet(e.ctx, "app-users"); err != nil {
		t.Fatal(err)
	}
	if ms, err := e.op.ListMaskSets(e.ctx); err != nil || len(ms) != 0 {
		t.Fatalf("after delete %+v %v", ms, err)
	}
}
