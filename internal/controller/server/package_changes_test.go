package server

import (
	"context"
	"encoding/json"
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

func inv(pkgs ...string) *api.Inventory {
	i := &api.Inventory{}
	for k := 0; k+1 < len(pkgs); k += 2 {
		i.Packages = append(i.Packages, api.InstalledPackage{Name: pkgs[k], EVR: pkgs[k+1]})
	}
	return i
}

// TestPackageChanges: installed, updated and removed packages, by name; nothing without a
// last inventory.
func TestPackageChanges(t *testing.T) {
	got := packageChanges(inv("mysql", "8.4.3-1.DBA", "mongosh", "2.14.0-1.DBA", "dba-agent", "1.4.1-1.DBA"),
		inv("mysql", "8.4.4-1.DBA", "dba-agent", "1.4.1-1.DBA", "node-exporter", "1.9.1-1.DBA"))
	want := []string{"mongosh removed (was 2.14.0)", "mysql 8.4.3 -> 8.4.4", "node-exporter installed 1.9.1"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("%d: %q, want %q", i, got[i].String(), want[i])
		}
	}
	if c := packageChanges(nil, inv("mysql", "8.4.4-1.DBA")); c != nil {
		t.Errorf("first inventory: %v", c)
	}
	if c := packageChanges(inv("mysql", "8.4.4-1.DBA"), inv()); c != nil {
		t.Errorf("a report with no package (failed read): %v", c)
	}
}

// TestPackageJobsSince: a package job that ran in the window owns the change; a backup, one that
// never started, or one that ended before the window does not.
func TestPackageJobsSince(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := t0.Add(d); return &v }
	jobs := []api.Job{
		{ID: "j-backup", Type: "backup", StartedAt: at(0)},
		{ID: "j-pending", Type: "update"},
		{ID: "j-old", Type: "update", StartedAt: at(-time.Hour), FinishedAt: at(-50 * time.Minute)},
		{ID: "j-running", Type: "tool_update", StartedAt: at(time.Minute)},
		{ID: "j-done", Type: "agent_update", StartedAt: at(-2 * time.Minute), FinishedAt: at(time.Minute)},
	}
	got := packageJobsSince(jobs, t0)
	if strings.Join(got, ",") != "j-done,j-running" {
		t.Fatalf("%v", got)
	}
}

// TestPackageAlerts: a manual change goes to Slack (prod warning, dev info) and the audit log; a
// change a package job made goes to the audit log only.
func TestPackageAlerts(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	st := store.NewMem()
	rec := &recNotifier{}
	s := &Server{cfg: config.Default(), store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: rec, summary: newSummaryState()}
	last := clock.Add(-5 * time.Minute)
	prod := api.Agent{ID: "a-prod", Hostname: "db-prod-01", Env: api.EnvProd, InventoryAt: &last}
	dev := api.Agent{ID: "a-dev", Hostname: "db-dev-01", Env: api.EnvDev, InventoryAt: &last}

	s.packageAlerts(ctx, prod, inv("mysql", "8.4.3-1.DBA"), inv("mysql", "8.4.4-1.DBA"))
	s.packageAlerts(ctx, dev, inv("mongosh", "2.14.0-1.DBA", "dba-agent", "1.4.1-1.DBA"), inv("dba-agent", "1.4.1-1.DBA"))
	s.packageAlerts(ctx, dev, inv("mongosh", "2.14.0-1.DBA"), inv("mongosh", "2.14.0-1.DBA")) // no change
	ev := rec.events()
	if len(ev) != 2 {
		t.Fatalf("events: %+v", ev)
	}
	if ev[0].Severity != notify.Warning || ev[0].Host != "db-prod-01" ||
		ev[0].Text != "db-prod-01: packages changed manually (no dba-agent job): mysql 8.4.3 -> 8.4.4" {
		t.Errorf("prod: %+v", ev[0])
	}
	if ev[1].Severity != notify.Info || !strings.Contains(ev[1].Text, "mongosh removed (was 2.14.0)") {
		t.Errorf("dev: %+v", ev[1])
	}

	// a job: the audit log names it, no Slack
	if err := st.UpsertAgent(ctx, dev); err != nil {
		t.Fatal(err)
	}
	started := clock.Add(-3 * time.Minute)
	if err := st.CreateJob(ctx, api.Job{ID: "j1", AgentID: "a-dev", Hostname: "db-dev-01", Env: api.EnvDev, Type: "tool_update",
		State: api.JobRunning, CreatedAt: started, StartedAt: &started}); err != nil {
		t.Fatal(err)
	}
	s.packageAlerts(ctx, dev, inv("mongosh", "2.14.0-1.DBA"), inv("mongosh", "2.14.3-1.DBA"))
	if n := len(rec.events()); n != 2 {
		t.Errorf("a job's change went to Slack: %d events", n)
	}
	au, err := st.ListAudit(ctx, store.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var by []string
	for _, e := range au {
		if e.Action != "package.changed" {
			continue
		}
		var p struct {
			By     string   `json:"by"`
			JobIDs []string `json:"job_ids"`
		}
		_ = json.Unmarshal(e.Params, &p)
		by = append(by, e.Target+":"+p.By+":"+strings.Join(p.JobIDs, ","))
	}
	if strings.Join(by, " ") != "db-dev-01:job:j1 db-dev-01:manual: db-prod-01:manual:" {
		t.Errorf("audit: %v", by)
	}
}
