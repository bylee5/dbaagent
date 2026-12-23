package e2e

import (
	"errors"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// waitRun waits until the schedule's newest run has no job left in a non-terminal state.
func (e *env) waitRun(t *testing.T, name string) (api.ScheduleRun, []api.Job) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		d, err := e.op.GetSchedule(e.ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Runs) > 0 {
			r := d.Runs[0]
			jobs, err := e.op.ListJobs(e.ctx, opclient.JobQuery{Run: r.ID})
			if err != nil {
				t.Fatal(err)
			}
			done := len(jobs) == r.Jobs
			for _, j := range jobs {
				done = done && j.State.Terminal()
			}
			if done {
				// read the run again: it was read before the jobs, and a halt changes the run
				// and cancels its jobs in one transaction
				if d, err = e.op.GetSchedule(e.ctx, name); err != nil {
					t.Fatal(err)
				}
				return d.Runs[0], jobs
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("run of %s did not finish", name)
	return api.ScheduleRun{}, nil
}

func TestSchedules(t *testing.T) {
	e := startController(t, func(c *ctrlcfg.Config) { c.SchedulerInterval = ctrlcfg.Duration(100 * time.Millisecond) })
	hosts := []string{"db-s1", "db-s2", "db-s3"}
	for _, h := range hosts {
		e.startAgent(t, h, api.EnvDev)
	}
	soon := func() *time.Time { t := time.Now().Add(300 * time.Millisecond); return &t }

	t.Run("rollout runs one host at a time", func(t *testing.T) {
		_, err := e.op.CreateSchedule(e.ctx, api.CreateScheduleRequest{
			Name: "rollout", JobType: "noop", Params: []byte(`{"sleep":"300ms"}`), RunAt: soon(),
			Target: api.Target{Env: api.EnvDev, Hosts: append(hosts, "db-gone")}, MaxParallel: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		r, jobs := e.waitRun(t, "rollout")
		if r.Status != api.RunStarted || len(jobs) != 3 {
			t.Fatalf("run %+v, %d jobs", r, len(jobs))
		}
		if r.Message == "" {
			t.Fatal("a host without agent must be reported in the run message")
		}
		for _, a := range jobs {
			if a.State != api.JobSucceeded {
				t.Fatalf("%s on %s: %s %s", a.ID, a.Hostname, a.State, a.Message)
			}
			for _, b := range jobs {
				// with max_parallel 1 no job is claimed before another has finished
				if a.ID != b.ID && a.StartedAt.Before(*b.FinishedAt) && b.StartedAt.Before(*a.FinishedAt) {
					t.Fatalf("%s and %s overlapped", a.Hostname, b.Hostname)
				}
			}
		}
		if d, _ := e.op.GetSchedule(e.ctx, "rollout"); d.Schedule.NextRunAt != nil {
			t.Fatal("a once schedule must not have a next run")
		}
	})

	t.Run("first failure halts the run", func(t *testing.T) {
		_, err := e.op.CreateSchedule(e.ctx, api.CreateScheduleRequest{
			Name: "bad-rollout", JobType: "noop", Params: []byte(`{"fail":"run"}`), RunAt: soon(),
			Target: api.Target{Env: api.EnvDev}, MaxParallel: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		r, jobs := e.waitRun(t, "bad-rollout")
		count := map[api.JobState]int{}
		for _, j := range jobs {
			count[j.State]++
		}
		if r.Status != api.RunHalted || count[api.JobFailed] != 1 || count[api.JobCanceled] != 2 {
			t.Fatalf("run %s %q, states %v", r.Status, r.Message, count)
		}
	})

	t.Run("cron fires repeatedly until disabled", func(t *testing.T) {
		_, err := e.op.CreateSchedule(e.ctx, api.CreateScheduleRequest{
			Name: "every-second", JobType: "noop", Cron: "* * * * * *", TZ: "UTC",
			Target: api.Target{Env: api.EnvDev, Hosts: []string{"db-s1"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			d, _ := e.op.GetSchedule(e.ctx, "every-second")
			return len(d.Runs) >= 2
		})
		if _, err := e.op.SetScheduleEnabled(e.ctx, "every-second", false); err != nil {
			t.Fatal(err)
		}
		before, _ := e.op.GetSchedule(e.ctx, "every-second")
		time.Sleep(1500 * time.Millisecond)
		after, _ := e.op.GetSchedule(e.ctx, "every-second")
		if len(after.Runs) != len(before.Runs) {
			t.Fatalf("disabled schedule fired: %d -> %d runs", len(before.Runs), len(after.Runs))
		}
	})

	t.Run("policy applies to schedules", func(t *testing.T) {
		at := time.Now().Add(time.Hour)
		req := api.CreateScheduleRequest{Name: "prod-update", JobType: "update", RunAt: &at, Target: api.Target{Env: api.EnvProd}}
		var oe *opclient.Error
		if _, err := e.op.CreateSchedule(e.ctx, req); !errors.As(err, &oe) || oe.Status != 428 {
			t.Fatalf("prod update without confirm: %v", err)
		}
		req.Confirm = "prod-update"
		if _, err := e.op.CreateSchedule(e.ctx, req); err != nil {
			t.Fatal(err)
		}
		req.Name, req.JobType = "restore-all", "restore"
		if _, err := e.op.CreateSchedule(e.ctx, req); !errors.As(err, &oe) || oe.Status != 400 {
			t.Fatalf("restore schedule: %v", err)
		}
	})
}
