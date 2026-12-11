package server

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// maintHost is a MySQL server with dba-agent, mysql-shell and node_exporter; the agent listed
// the repositories.
func maintHost(host string, env api.Env, mysql, nodeExp string) api.Agent {
	at := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	return api.Agent{ID: "a-" + host, Hostname: host, Env: env, AgentVersion: "0.1.0", Inventory: &api.Inventory{
		Packages: []api.InstalledPackage{
			{Name: "mysql", EVR: mysql, Latest: "2:8.4.13-1.DBA", VersionsAt: at,
				Versions: []string{"2:8.4.4-1.DBA", "2:8.4.12-1.DBA", "2:8.4.13-1.DBA"}},
			{Name: "dba-agent", EVR: "2:0.1.0-1.DBA", Latest: "2:0.1.0-1.DBA", Versions: []string{"2:0.1.0-1.DBA"}},
			{Name: "mysql-shell", EVR: "2:8.4.12-1.DBA", Latest: "2:8.4.12-1.DBA", Versions: []string{"2:8.4.4-1.DBA", "2:8.4.12-1.DBA"}},
			{Name: "node-exporter", EVR: nodeExp, Latest: "2:1.9.1-1.DBA", Versions: []string{"2:1.8.2-1.DBA", "2:1.9.0-1.DBA", "2:1.9.1-1.DBA"}},
		},
		Exporters: []api.ExporterStatus{{Name: "node_exporter", EVR: nodeExp, Active: true}},
		Instances: []api.Instance{{Engine: "mysql", Version: mysql, Active: true}},
	}}
}

func TestVersionLists(t *testing.T) {
	a := maintHost("db-dev-01", api.EnvDev, "2:8.4.4-1.DBA", "2:1.8.2-1.DBA")
	b := maintHost("db-prod-01", api.EnvProd, "2:8.4.12-1.DBA", "2:1.9.0-1.DBA")
	recs := map[recKey]api.Recommendation{{"mysql", "mysql84"}: {Program: "mysql", Repo: "mysql84", Version: "2:8.4.12-1.DBA"}}
	ls := versionLists(a, fleetUsage([]api.Agent{a, b}), recs, []api.CompatRule{store.DefaultCompat})
	var mysql *api.VersionList
	for i := range ls {
		if ls[i].Program == "mysql" {
			mysql = &ls[i]
		}
	}
	if mysql == nil || mysql.Repo != "mysql84" || len(mysql.Versions) != 3 {
		t.Fatalf("mysql list %+v", ls)
	}
	v := mysql.Versions // newest first
	if v[0].EVR != "2:8.4.13-1.DBA" || !v[0].Latest || v[0].Recommended {
		t.Errorf("newest %+v", v[0])
	}
	if v[1].EVR != "2:8.4.12-1.DBA" || !v[1].Recommended || v[1].UsedBy[api.EnvProd] != 1 {
		t.Errorf("recommended %+v", v[1])
	}
	if !v[2].Installed || v[2].UsedBy[api.EnvDev] != 1 {
		t.Errorf("installed %+v", v[2])
	}
	// D15: 8.4.13 needs a Shell >= 8.4.13, which the host does not know of
	if v[0].Backup == nil || v[0].Backup.OK || v[1].Backup == nil || !v[1].Backup.OK {
		t.Errorf("backup %+v %+v", v[0].Backup, v[1].Backup)
	}
}

func TestPendingItems(t *testing.T) {
	a := maintHost("db-dev-01", api.EnvDev, "2:8.4.4-1.DBA", "2:1.8.2-1.DBA")
	recs := map[recKey]api.Recommendation{
		{"mysql", "mysql84"}: {Program: "mysql", Repo: "mysql84", Version: "2:8.4.12-1.DBA"},
	}
	nb := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	active := []api.Change{{ID: "c-1", State: api.ChangePending, CreatedBy: autoUser, NotBefore: nb,
		Items: []api.ChangeItem{{Program: "node_exporter", Action: api.ActionUpdate, Version: "2:1.9.1-1.DBA"}}}}
	got := map[string]api.PendingItem{}
	for _, it := range pendingItems(a, recs, active) {
		got[it.Program] = it
	}
	if len(got) != 2 {
		t.Fatalf("pending %+v", got)
	}
	if m := got["mysql"]; m.State != api.PendingAvailable || m.Target != "2:8.4.12-1.DBA" || !m.Recommended || m.Repo != "mysql84" {
		t.Errorf("mysql %+v", m)
	}
	if n := got["node_exporter"]; n.State != api.PendingAuto || n.ChangeID != "c-1" || n.Target != "2:1.9.1-1.DBA" || !n.NotBefore.Equal(nb) {
		t.Errorf("node_exporter %+v", n)
	}
	// at the recommendation, with a newer build: shown, not offered
	b := maintHost("db-dev-02", api.EnvDev, "2:8.4.12-1.DBA", "2:1.9.1-1.DBA")
	its := pendingItems(b, recs, nil)
	if len(its) != 1 || its[0].State != api.PendingNotRecommended || its[0].Target != "2:8.4.13-1.DBA" {
		t.Fatalf("not recommended %+v", its)
	}
}

func TestAutoItems(t *testing.T) {
	set := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	recs := map[recKey]api.Recommendation{
		{"node_exporter", "node-exporter1"}: {Program: "node_exporter", Repo: "node-exporter1", Version: "2:1.9.1-1.DBA", SetAt: set},
		// engines are not upgraded automatically yet
		{"mysql", "mysql84"}: {Program: "mysql", Repo: "mysql84", Version: "2:8.4.13-1.DBA", SetAt: set},
	}
	dev := maintHost("db-dev-01", api.EnvDev, "2:8.4.4-1.DBA", "2:1.8.2-1.DBA")
	stg := maintHost("db-stg-01", api.EnvStg, "2:8.4.4-1.DBA", "2:1.8.2-1.DBA")
	prod := maintHost("db-prod-01", api.EnvProd, "2:8.4.4-1.DBA", "2:1.8.2-1.DBA")
	fleet := []api.Agent{dev, stg, prod}
	want := func(a api.Agent, now time.Time, n int) {
		t.Helper()
		got := autoItems(a, fleet, recs, now)
		if len(got) != n {
			t.Fatalf("%s at %s: %+v, want %d", a.Hostname, now.Format("01-02"), got, n)
		}
		if n == 1 && (got[0].Program != "node_exporter" || got[0].Version != "2:1.9.1-1.DBA" || got[0].Action != api.ActionUpdate) {
			t.Fatalf("item %+v", got[0])
		}
	}
	want(dev, set, 1)
	want(stg, set.Add(4*24*time.Hour), 0) // dev has not upgraded yet
	fleet[0] = maintHost("db-dev-01", api.EnvDev, "2:8.4.4-1.DBA", "2:1.9.1-1.DBA")
	want(stg, set.Add(2*24*time.Hour), 0) // waiting 3 days
	want(stg, set.Add(3*24*time.Hour), 1)
	want(prod, set.Add(7*24*time.Hour), 0) // stg not upgraded
	fleet[1] = maintHost("db-stg-01", api.EnvStg, "2:8.4.4-1.DBA", "2:1.9.1-1.DBA")
	want(prod, set.Add(5*24*time.Hour), 0) // 6 days for prod
	want(prod, set.Add(6*24*time.Hour), 1)

	halted := recs[recKey{"node_exporter", "node-exporter1"}]
	halted.HaltedAt = &set
	recs[recKey{"node_exporter", "node-exporter1"}] = halted
	want(dev, set, 0)
}

func TestAutoUpgradeTick(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 10, 17, 30, 0, 0, time.UTC) // 12-11 02:30 KST, 30 minutes before 03:00-06:00
	s := &Server{cfg: config.Default(), store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	a := maintHost("db-dev-01", api.EnvDev, "2:8.4.4-1.DBA", "2:1.8.2-1.DBA")
	inv := *a.Inventory
	a.Inventory = nil
	a.EnrolledAt, a.LastSeen = clock, clock
	if err := st.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := st.SetInventory(ctx, a.ID, inv, clock); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRecommendation(ctx, api.Recommendation{Program: "node_exporter", Repo: "node-exporter1", Version: "2:1.9.1-1.DBA", SetBy: "alice", SetAt: clock}); err != nil {
		t.Fatal(err)
	}
	changes := func() []api.Change {
		t.Helper()
		cs, err := st.ListChanges(ctx, store.ChangeFilter{AgentID: a.ID})
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	s.autoUpgradeTick(ctx, clock)
	if n := len(changes()); n != 0 {
		t.Fatalf("auto upgrade off: %d changes", n)
	}
	if err := st.SetEnvAutoUpgrade(ctx, api.EnvAutoUpgrade{Env: api.EnvDev, Enabled: true, UpdatedBy: "alice", UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	s.autoUpgradeTick(ctx, clock.Add(-time.Hour)) // 90 minutes before: too early
	if n := len(changes()); n != 0 {
		t.Fatalf("too early: %d changes", n)
	}
	s.autoUpgradeTick(ctx, clock)
	s.autoUpgradeTick(ctx, clock.Add(time.Minute))
	cs := changes()
	if len(cs) != 1 || cs[0].CreatedBy != autoUser || cs[0].When != api.ChangeMaintenance || len(cs[0].Items) != 1 ||
		cs[0].Items[0].Program != "node_exporter" || cs[0].Items[0].Version != "2:1.9.1-1.DBA" ||
		!cs[0].NotBefore.Equal(time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("auto change %+v", cs)
	}
	// skipping it (cancel) keeps the window skipped
	if _, _, err := st.StopChange(ctx, cs[0].ID, api.ChangeCanceled, "canceled by alice", clock); err != nil {
		t.Fatal(err)
	}
	s.autoUpgradeTick(ctx, clock.Add(2*time.Minute))
	if n := len(changes()); n != 1 {
		t.Fatalf("skipped window made again: %d changes", n)
	}
	// the next day's window gets one; it fails, which halts the recommendation everywhere
	clock = clock.Add(24 * time.Hour)
	s.autoUpgradeTick(ctx, clock)
	cs = changes()
	if len(cs) != 2 || cs[0].State != api.ChangePending {
		t.Fatalf("next day %+v", cs)
	}
	j, err := st.ClaimNextJob(ctx, a.ID, cs[0].NotBefore.Add(time.Minute))
	if err != nil || j == nil {
		t.Fatalf("claim %v %v", j, err)
	}
	for _, to := range []api.JobState{api.JobFailed} {
		cur, _ := st.GetJob(ctx, j.ID)
		if _, err := st.UpdateJob(ctx, j.ID, store.JobUpdate{From: cur.State, To: to, Message: "boom", Time: clock}); err != nil {
			t.Fatal(err)
		}
	}
	s.settleChange(ctx, cs[0].ID)
	rs, _ := st.ListRecommendations(ctx)
	if len(rs) != 1 || rs[0].HaltedAt == nil || !strings.Contains(rs[0].HaltReason, cs[0].ID) {
		t.Fatalf("not halted: %+v", rs)
	}
	clock = clock.Add(24 * time.Hour)
	s.autoUpgradeTick(ctx, clock)
	if n := len(changes()); n != 2 {
		t.Fatalf("halted but made again: %d changes", n)
	}
}
