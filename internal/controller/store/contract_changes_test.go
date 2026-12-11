package store

import (
	"errors"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// mustChange creates change id on agent a1 with steps jobs ids id-1, id-2, ...
func mustChange(t *testing.T, s Store, id string, steps int, nb, na time.Time) api.Change {
	t.Helper()
	c := api.Change{ID: id, AgentID: "a1", Hostname: "h1", Env: api.EnvDev, CreatedBy: "alice", CreatedAt: t0,
		When: api.ChangeMaintenance, NotBefore: nb, NotAfter: na, State: api.ChangePending,
		Items: []api.ChangeItem{{Program: "node_exporter", Action: "install"}}}
	var jobs []api.Job
	for i := 1; i <= steps; i++ {
		c.Steps = append(c.Steps, api.PlanStep{Step: i, Program: "p", Action: "install", Type: "noop"})
		nbi, nai := nb, na
		jobs = append(jobs, api.Job{ID: id + "-" + string(rune('0'+i)), Type: "noop", AgentID: "a1", Hostname: "h1",
			Env: api.EnvDev, State: api.JobPending, CreatedBy: "alice", CreatedAt: t0, NotBefore: &nbi, NotAfter: &nai,
			ChangeID: id, Step: i})
	}
	if err := s.CreateChange(ctx, c, jobs); err != nil {
		t.Fatal(err)
	}
	return c
}

func finish(t *testing.T, s Store, id string, to api.JobState, at time.Time) {
	t.Helper()
	j, err := s.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if j.State == api.JobAccepted && to == api.JobSucceeded {
		for _, next := range []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck} {
			if j, err = s.UpdateJob(ctx, id, JobUpdate{From: j.State, To: next, Time: at}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.UpdateJob(ctx, id, JobUpdate{From: j.State, To: to, Message: "m", Time: at}); err != nil {
		t.Fatal(err)
	}
}

func TestContractChangeSteps(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "h1")
		mustChange(t, s, "c1", 3, t0, t0.Add(3*time.Hour))
		if err := s.CreateChange(ctx, api.Change{ID: "c2", AgentID: "a1", Hostname: "h1", Env: api.EnvDev,
			CreatedAt: t0, NotBefore: t0, NotAfter: t0, State: api.ChangePending}, nil); !errors.Is(err, ErrConflict) {
			t.Fatalf("second unfinished change: %v", err)
		}
		if j, _ := s.ClaimNextJob(ctx, "a1", t0.Add(-time.Minute)); j != nil {
			t.Fatalf("claimed before not_before: %s", j.ID)
		}
		j, err := s.ClaimNextJob(ctx, "a1", t0.Add(time.Minute))
		if err != nil || j == nil || j.ID != "c1-1" || j.ChangeID != "c1" || j.Step != 1 {
			t.Fatalf("first claim: %+v %v", j, err)
		}
		if j, _ := s.ClaimNextJob(ctx, "a1", t0.Add(time.Minute)); j != nil {
			t.Fatalf("step 2 claimed while step 1 runs: %s", j.ID)
		}
		c, n, err := s.SettleChange(ctx, "c1", t0.Add(time.Minute))
		if err != nil || n != 0 || c.State != api.ChangeRunning || len(c.Jobs) != 3 || c.Jobs[0].Step != 1 {
			t.Fatalf("settle running: %+v %d %v", c, n, err)
		}
		finish(t, s, "c1-1", api.JobSucceeded, t0.Add(2*time.Minute))
		if j, _ := s.ClaimNextJob(ctx, "a1", t0.Add(3*time.Minute)); j == nil || j.ID != "c1-2" {
			t.Fatalf("step 2 after step 1 succeeded: %+v", j)
		}
		finish(t, s, "c1-2", api.JobFailed, t0.Add(4*time.Minute))
		if j, _ := s.ClaimNextJob(ctx, "a1", t0.Add(5*time.Minute)); j != nil {
			t.Fatalf("step 3 claimed after step 2 failed: %s", j.ID)
		}
		c, n, err = s.SettleChange(ctx, "c1", t0.Add(5*time.Minute))
		if err != nil || n != 1 || c.State != api.ChangeFailed || c.FinishedAt == nil || c.Message != "step 2 (noop) FAILED: m" {
			t.Fatalf("settle failed: %+v %d %v", c, n, err)
		}
		if c.Jobs[2].State != api.JobCanceled {
			t.Fatalf("step 3 is %s", c.Jobs[2].State)
		}
		if c, n, _ := s.SettleChange(ctx, "c1", t0.Add(6*time.Minute)); n != 0 || c.State != api.ChangeFailed {
			t.Fatalf("settling a done change changed it: %s %d", c.State, n)
		}
		// done: a new change may start
		mustChange(t, s, "c3", 2, t0, t0.Add(time.Hour))
		active, _ := s.ListChanges(ctx, ChangeFilter{AgentID: "a1", Active: true})
		all, _ := s.ListChanges(ctx, ChangeFilter{})
		if len(active) != 1 || active[0].ID != "c3" || len(all) != 2 || len(active[0].Jobs) != 2 {
			t.Fatalf("list: active %d all %d", len(active), len(all))
		}
		if _, err := s.GetChange(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("get unknown: %v", err)
		}
	})
}

func TestContractChangeAllSucceed(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "h1")
		mustChange(t, s, "c1", 2, t0, t0.Add(time.Hour))
		for _, id := range []string{"c1-1", "c1-2"} {
			j, _ := s.ClaimNextJob(ctx, "a1", t0)
			if j == nil || j.ID != id {
				t.Fatalf("claim %s: %+v", id, j)
			}
			finish(t, s, id, api.JobSucceeded, t0)
		}
		c, _, err := s.SettleChange(ctx, "c1", t0.Add(time.Minute))
		if err != nil || c.State != api.ChangeSucceeded || c.FinishedAt == nil {
			t.Fatalf("%+v %v", c, err)
		}
		got, _ := s.GetChange(ctx, "c1")
		if got.When != api.ChangeMaintenance || !got.NotAfter.Equal(t0.Add(time.Hour)) || len(got.Items) != 1 || len(got.Steps) != 2 {
			t.Fatalf("round trip: %+v", got)
		}
	})
}

func TestContractChangeExpireAndStop(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "h1")
		mustChange(t, s, "c1", 2, t0, t0.Add(time.Hour))
		// nobody claimed before not_after
		if _, err := s.ExpireJobs(ctx, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		c, _, _ := s.SettleChange(ctx, "c1", t0.Add(2*time.Hour))
		if c.State != api.ChangeExpired {
			t.Fatalf("state %s", c.State)
		}

		mustChange(t, s, "c2", 2, t0, t0.Add(time.Hour))
		c, n, err := s.StopChange(ctx, "c2", api.ChangeCanceled, "canceled by bob", t0)
		if err != nil || n != 2 || c.State != api.ChangeCanceled || c.Message != "canceled by bob" || c.Jobs[0].State != api.JobCanceled {
			t.Fatalf("stop: %+v %d %v", c, n, err)
		}
		if c, n, _ := s.StopChange(ctx, "c2", api.ChangeDenied, "x", t0); n != 0 || c.State != api.ChangeCanceled {
			t.Fatalf("stopped twice: %s %d", c.State, n)
		}
	})
}

func TestContractMaintWindow(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		a := mustAgent(t, s, "a1", "h1")
		if err := s.SetMaintWindow(ctx, "a1", "02:00-05:00"); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertAgent(ctx, a); err != nil { // re-enrollment keeps it
			t.Fatal(err)
		}
		if got, _ := s.GetAgentByHostname(ctx, "h1"); got.MaintWindow != "02:00-05:00" {
			t.Fatalf("window %q", got.MaintWindow)
		}
		if err := s.SetMaintWindow(ctx, "ghost", "x"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown agent: %v", err)
		}
	})
}
