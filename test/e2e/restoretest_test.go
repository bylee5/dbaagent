package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
)

// TestRestoreTest drives a restore_test through the controller with hand-made agents: the
// controller picks the newest consistent backup of the source, and a successful run marks that
// backup verified and reports an RTO overrun (DESIGN 8).
func TestRestoreTest(t *testing.T) {
	e := startController(t, func(c *ctrlcfg.Config) { c.SchedulerInterval = ctrlcfg.Duration(100 * time.Millisecond) })
	src := e.enrolledClient(t, "db-src")
	tst := e.enrolledClient(t, "db-test")
	// the controller checks the target before it creates the job (restore plan)
	if err := tst.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Version: "2:8.4.13-1.DBA", Managed: true, Active: true}},
		Packages: []api.InstalledPackage{{Name: "mysql", EVR: "2:8.4.13-1.DBA"}, {Name: "mysql-shell", EVR: "2:8.4.8-1.DBA"}}}); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	put := func(id string, started time.Time, consistent bool) {
		t.Helper()
		b := api.Backup{ID: id, Status: api.BackupOK, Manifest: api.Manifest{
			BackupID: id, Env: api.EnvDev, Hostname: "db-src", Engine: api.EngineMySQL,
			StartedAt: started, FinishedAt: started.Add(time.Minute), Consistent: consistent,
			Prefix: "backups/dev/db-src/mysql/full/" + id + "/", DataBytes: 600 << 30,
		}}
		if err := src.PutBackup(e.ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	put("20261201T030000Z-aaaaaa", t0, true)
	put("20261202T030000Z-bbbbbb", t0.Add(24*time.Hour), true)
	put("20261202T120000Z-cccccc", t0.Add(33*time.Hour), false) // newest, but inconsistent

	t.Run("params are required", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-test", Type: "restore_test",
			Params: json.RawMessage(`{"engine":"mysql"}`)})
		if err == nil || !strings.Contains(err.Error(), "source_host") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("another env's backups are looked up in that env", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-test", Type: "restore_test",
			Params: json.RawMessage(`{"engine":"mysql","source_host":"db-src","source_env":"stg"}`)})
		if err == nil || !strings.Contains(err.Error(), "no successful consistent mysql backup of db-src (stg)") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("a source without backups is refused", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-test", Type: "restore_test",
			Params: json.RawMessage(`{"engine":"mongodb","source_host":"db-src"}`)})
		if err == nil || !strings.Contains(err.Error(), "no successful consistent mongodb backup of db-src") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("the restore plan is enforced on job create", func(t *testing.T) {
		// db-src reports no MySQL: dbactl job create gets the same checks as the restore page
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-src", Type: "restore_test",
			Params: json.RawMessage(`{"engine":"mysql","source_host":"db-src"}`)})
		if err == nil || !strings.Contains(err.Error(), "restore checks failed") || !strings.Contains(err.Error(), "target:") {
			t.Fatalf("got %v", err)
		}
	})

	j := e.job(t, "db-test", "restore_test", `{"engine":"mysql","source_host":"db-src"}`, nil)
	var p api.RestoreTestParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		t.Fatal(err)
	}
	if p.BackupID != "20261202T030000Z-bbbbbb" || p.SourceEnv != api.EnvDev {
		t.Fatalf("the controller should pick the newest consistent backup: %+v", p)
	}

	// the test server's agent runs it: 600GB of MySQL has an 8h target, it took 9h
	got, err := tst.NextJob(e.ctx, time.Second)
	if err != nil || got == nil || got.ID != j.ID {
		t.Fatalf("claim: %+v %v", got, err)
	}
	res := api.RestoreTestResult{
		RestoreResult: api.RestoreResult{Engine: api.EngineMySQL, Mode: api.RestoreNewHost, BackupID: p.BackupID, DataBytes: 600 << 30},
		Source:        "db-src", Seconds: 9 * 3600, RTOTarget: api.RTOTarget(api.EngineMySQL, 600<<30).Seconds(), RTOExceeded: true,
	}
	raw, _ := json.Marshal(res)
	for _, st := range []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded} {
		ev := api.JobEvent{State: st}
		if st == api.JobSucceeded {
			ev.Result = raw
		}
		if _, err := tst.Report(e.ctx, j.ID, ev); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	b, err := e.op.GetBackup(e.ctx, p.BackupID)
	if err != nil || b.VerifiedAt == nil {
		t.Fatalf("backup should be verified: %+v %v", b, err)
	}
	if other, _ := e.op.GetBackup(e.ctx, "20261201T030000Z-aaaaaa"); other.VerifiedAt != nil {
		t.Fatal("only the restored backup is verified")
	}
	e.alerts.wait(t, "took 9h0m0s, over the RTO target 8h0m0s")

	t.Run("a scheduled run without a backup is skipped", func(t *testing.T) {
		at := time.Now().Add(300 * time.Millisecond)
		if _, err := e.op.CreateSchedule(e.ctx, api.CreateScheduleRequest{
			Name: "rt-none", RunAt: &at, JobType: "restore_test",
			Params: json.RawMessage(`{"engine":"mongodb","source_host":"db-src"}`),
			Target: api.Target{Env: api.EnvDev, Hosts: []string{"db-test"}},
		}); err != nil {
			t.Fatal(err)
		}
		r, jobs := e.waitRun(t, "rt-none")
		if r.Status != api.RunSkipped || len(jobs) != 0 || !strings.Contains(r.Message, "no successful consistent mongodb backup") {
			t.Fatalf("run %+v jobs %d", r, len(jobs))
		}
	})
}
