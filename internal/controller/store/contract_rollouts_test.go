package store

import (
	"errors"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// rolloutParts builds a one-step change for each host (agent id = host) with env envs[i].
func rolloutParts(id string, hosts []string, envs []api.Env) ([]api.Change, [][]api.Job) {
	var cs []api.Change
	var js [][]api.Job
	nb, na := t0, t0.Add(3*time.Hour)
	for i, h := range hosts {
		cid := id + "-" + h
		cs = append(cs, api.Change{ID: cid, AgentID: h, Hostname: h, Env: envs[i], CreatedBy: "alice", CreatedAt: t0,
			When: api.ChangeNow, NotBefore: nb, NotAfter: na, State: api.ChangePending,
			Items: []api.ChangeItem{{Program: "node_exporter", Action: "upgrade"}},
			Steps: []api.PlanStep{{Step: 1, Program: "node_exporter", Action: "upgrade", Type: "noop"}}})
		nbi, nai := nb, na
		js = append(js, []api.Job{{ID: cid + "-1", Type: "noop", AgentID: h, Hostname: h, Env: envs[i],
			State: api.JobPending, CreatedBy: "alice", CreatedAt: t0, NotBefore: &nbi, NotAfter: &nai, Step: 1}})
	}
	return cs, js
}

func envAgent(t *testing.T, s Store, id string, env api.Env) {
	t.Helper()
	if err := s.UpsertAgent(ctx, api.Agent{ID: id, Hostname: id, Env: env, CertSerial: "s-" + id, EnrolledAt: t0}); err != nil {
		t.Fatal(err)
	}
}

func claimed(t *testing.T, s Store, agent string, at time.Time) string {
	t.Helper()
	j, err := s.ClaimNextJob(ctx, agent, at)
	if err != nil {
		t.Fatal(err)
	}
	if j == nil {
		return ""
	}
	return j.ID
}

func TestContractRolloutOrder(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		hosts := []string{"p1", "s1", "d1", "d2"}
		envs := []api.Env{api.EnvProd, api.EnvStg, api.EnvDev, api.EnvDev}
		for i, h := range hosts {
			envAgent(t, s, h, envs[i])
		}
		r := api.Rollout{ID: "r1", Program: "node_exporter", Action: "upgrade", When: api.ChangeNow, MaxParallel: 1,
			State: api.RolloutRunning, CreatedBy: "alice", CreatedAt: t0, Excluded: map[string]string{"x1": "no permission"}}
		cs, js := rolloutParts("r1", hosts, envs)
		if err := s.CreateRollout(ctx, r, cs, js); err != nil {
			t.Fatal(err)
		}
		at := t0.Add(time.Minute)
		// env order: prod and stg wait for dev; max_parallel 1: one dev at a time
		if id := claimed(t, s, "p1", at); id != "" {
			t.Fatalf("prod claimed before dev: %s", id)
		}
		if id := claimed(t, s, "s1", at); id != "" {
			t.Fatalf("stg claimed before dev: %s", id)
		}
		if id := claimed(t, s, "d1", at); id != "r1-d1-1" {
			t.Fatalf("d1: %q", id)
		}
		if id := claimed(t, s, "d2", at); id != "" {
			t.Fatalf("d2 claimed over max_parallel: %s", id)
		}
		finish(t, s, "r1-d1-1", api.JobSucceeded, at)
		if id := claimed(t, s, "s1", at); id != "" {
			t.Fatalf("stg claimed while d2 not done: %s", id)
		}
		if id := claimed(t, s, "d2", at); id != "r1-d2-1" {
			t.Fatalf("d2: %q", id)
		}
		finish(t, s, "r1-d2-1", api.JobSucceeded, at)
		if id := claimed(t, s, "s1", at); id != "r1-s1-1" {
			t.Fatalf("s1: %q", id)
		}
		finish(t, s, "r1-s1-1", api.JobFailed, at)
		// the store does not halt on failure; the server stops the rest
		if id := claimed(t, s, "p1", at); id != "r1-p1-1" {
			t.Fatalf("p1: %q", id)
		}

		got, err := s.GetRollout(ctx, "r1")
		if err != nil || len(got.Changes) != 4 || got.Changes[0].Hostname != "d1" || got.Changes[3].Hostname != "p1" ||
			got.Changes[0].RolloutID != "r1" || len(got.Changes[0].Jobs) != 1 || got.Excluded["x1"] != "no permission" ||
			got.MaxParallel != 1 || got.State != api.RolloutRunning {
			t.Fatalf("get: %+v %v", got, err)
		}
		c, err := s.GetChange(ctx, "r1-s1")
		if err != nil || c.RolloutID != "r1" {
			t.Fatalf("change rollout id: %+v %v", c, err)
		}
		list, err := s.ListRollouts(ctx, RolloutFilter{Active: true})
		if err != nil || len(list) != 1 || len(list[0].Changes) != 4 {
			t.Fatalf("list active: %+v %v", list, err)
		}
		end := t0.Add(time.Hour)
		got, err = s.EndRollout(ctx, "r1", api.RolloutFailed, "1 failed", end)
		if err != nil || got.State != api.RolloutFailed || got.FinishedAt == nil || !got.FinishedAt.Equal(end) {
			t.Fatalf("end: %+v %v", got, err)
		}
		got, err = s.EndRollout(ctx, "r1", api.RolloutCanceled, "late", end.Add(time.Hour))
		if err != nil || got.State != api.RolloutFailed || got.Message != "1 failed" {
			t.Fatalf("end twice: %+v %v", got, err)
		}
		if list, _ := s.ListRollouts(ctx, RolloutFilter{Active: true}); len(list) != 0 {
			t.Fatalf("active after end: %d", len(list))
		}
		if list, _ := s.ListRollouts(ctx, RolloutFilter{}); len(list) != 1 {
			t.Fatalf("all: %d", len(list))
		}
		if _, err := s.GetRollout(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
	})
}

func TestContractRolloutParallelNoOrder(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		hosts := []string{"p1", "s1", "d1"}
		envs := []api.Env{api.EnvProd, api.EnvStg, api.EnvDev}
		for i, h := range hosts {
			envAgent(t, s, h, envs[i])
		}
		r := api.Rollout{ID: "r2", Program: "node_exporter", Action: "upgrade", When: api.ChangeNow, MaxParallel: 2,
			NoEnvOrder: true, State: api.RolloutRunning, CreatedBy: "alice", CreatedAt: t0}
		cs, js := rolloutParts("r2", hosts, envs)
		if err := s.CreateRollout(ctx, r, cs, js); err != nil {
			t.Fatal(err)
		}
		at := t0.Add(time.Minute)
		if id := claimed(t, s, "p1", at); id != "r2-p1-1" {
			t.Fatalf("p1: %q", id)
		}
		if id := claimed(t, s, "s1", at); id != "r2-s1-1" {
			t.Fatalf("s1: %q", id)
		}
		if id := claimed(t, s, "d1", at); id != "" {
			t.Fatalf("third over max_parallel 2: %s", id)
		}
		// a stopped change no longer counts
		if _, _, err := s.StopChange(ctx, "r2-p1", api.ChangeCanceled, "stop", at); err != nil {
			t.Fatal(err)
		}
		finish(t, s, "r2-p1-1", api.JobFailed, at)
		if id := claimed(t, s, "d1", at); id != "r2-d1-1" {
			t.Fatalf("d1 after p1 done: %q", id)
		}
	})
}

func TestContractRolloutConflict(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		envAgent(t, s, "d1", api.EnvDev)
		envAgent(t, s, "d2", api.EnvDev)
		cs, js := rolloutParts("r0", []string{"d2"}, []api.Env{api.EnvDev})
		if err := s.CreateChange(ctx, cs[0], js[0]); err != nil {
			t.Fatal(err)
		}
		r := api.Rollout{ID: "r3", Program: "node_exporter", Action: "upgrade", When: api.ChangeNow, MaxParallel: 1,
			State: api.RolloutRunning, CreatedBy: "alice", CreatedAt: t0}
		cs, js = rolloutParts("r3", []string{"d1", "d2"}, []api.Env{api.EnvDev, api.EnvDev})
		if err := s.CreateRollout(ctx, r, cs, js); !errors.Is(err, ErrConflict) {
			t.Fatalf("d2 has an open change: %v", err)
		}
		if _, err := s.GetRollout(ctx, "r3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rollout left behind: %v", err)
		}
		if _, err := s.GetChange(ctx, "r3-d1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("change left behind: %v", err)
		}
	})
}
