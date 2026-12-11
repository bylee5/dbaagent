package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// ChangeFilter narrows ListChanges. Zero values mean "any".
type ChangeFilter struct {
	AgentID string
	Active  bool // pending or running
	Limit   int
}

// ChangeStore keeps server changes (docs/server-edit.md) and maintenance windows.
type ChangeStore interface {
	// CreateChange records the change and creates its jobs (one per step, ChangeID and Step
	// set) in one transaction. ErrConflict if the agent has a change that is not done.
	CreateChange(ctx context.Context, c api.Change, jobs []api.Job) error
	// GetChange returns the change with its jobs ordered by step.
	GetChange(ctx context.Context, id string) (api.Change, error)
	// ListChanges lists changes newest first, with their jobs.
	ListChanges(ctx context.Context, f ChangeFilter) ([]api.Change, error)
	// SettleChange brings the change's state in line with its jobs: running once a step
	// started, succeeded when all did, and when a step ended without success the change
	// ends (failed, expired or canceled) and its PENDING steps are canceled. It returns the
	// change and how many jobs it canceled. A change that is done is left alone.
	SettleChange(ctx context.Context, id string, at time.Time) (api.Change, int, error)
	// StopChange cancels the change's PENDING jobs and ends it with state and message,
	// unless it is done already.
	StopChange(ctx context.Context, id, state, message string, at time.Time) (api.Change, int, error)
	// SetMaintWindow sets the agent's maintenance window ("" for the default).
	SetMaintWindow(ctx context.Context, agentID, window string) error
	// SetAutoUpgrade sets the agent's automatic minor upgrade ("", on or off).
	SetAutoUpgrade(ctx context.Context, agentID, mode string) error
	// ListEnvAutoUpgrade lists the envs whose default was set.
	ListEnvAutoUpgrade(ctx context.Context) ([]api.EnvAutoUpgrade, error)
	SetEnvAutoUpgrade(ctx context.Context, e api.EnvAutoUpgrade) error
	// ListRecommendations lists them by program and repository.
	ListRecommendations(ctx context.Context) ([]api.Recommendation, error)
	// PutRecommendation inserts or replaces the recommendation of (Program, Repo).
	PutRecommendation(ctx context.Context, r api.Recommendation) error
	// DeleteRecommendation removes one; ErrNotFound if there is none.
	DeleteRecommendation(ctx context.Context, program, repo string) error
	// HaltRecommendation marks the recommendation halted, provided it still recommends
	// version and is not halted yet; it reports whether this call halted it.
	HaltRecommendation(ctx context.Context, program, repo, version, reason string, at time.Time) (bool, error)

	// CreateRollout records the rollout and its changes with their jobs (changes[i] has
	// jobs[i]) in one transaction. ErrConflict if one of the agents has a change that is not
	// done.
	CreateRollout(ctx context.Context, r api.Rollout, changes []api.Change, jobs [][]api.Job) error
	// GetRollout returns the rollout with its changes and their jobs.
	GetRollout(ctx context.Context, id string) (api.Rollout, error)
	// ListRollouts lists rollouts newest first, with their changes.
	ListRollouts(ctx context.Context, f RolloutFilter) ([]api.Rollout, error)
	// EndRollout gives a running rollout its final state; a done one is left alone.
	EndRollout(ctx context.Context, id, state, message string, at time.Time) (api.Rollout, error)
}

// RolloutFilter narrows ListRollouts.
type RolloutFilter struct {
	Active bool
	Limit  int
}

// rolloutEnvRank orders envs in a rollout: dev first, then stg, then prod.
func rolloutEnvRank(e api.Env) int {
	switch e {
	case api.EnvDev:
		return 0
	case api.EnvStg:
		return 1
	}
	return 2
}

// rolloutChange is what the claim rule needs to know of a change in a rollout.
type rolloutChange struct {
	ID      string
	Env     api.Env
	Started bool // a step left PENDING
	Done    bool
}

// rolloutBlocks reports whether a step of change self may not be claimed yet because of its
// rollout (docs/package-view.md 6): a change that has not started waits while max_parallel
// other changes of the rollout are under way, and, unless envs may overlap, while a change
// of an earlier env is not done.
func rolloutBlocks(self rolloutChange, maxParallel int, envOrder bool, all []rolloutChange) bool {
	if self.Started {
		return false // counted already; its later steps follow the change's own rule
	}
	if maxParallel < 1 {
		maxParallel = 1
	}
	running := 0
	for _, o := range all {
		if o.ID == self.ID || o.Done {
			continue
		}
		if o.Started {
			running++
		}
		if envOrder && rolloutEnvRank(o.Env) < rolloutEnvRank(self.Env) {
			return true
		}
	}
	return running >= maxParallel
}

func jobsStarted(jobs []api.Job) bool {
	for _, j := range jobs {
		if j.State != api.JobPending {
			return true
		}
	}
	return false
}

func jobsDone(jobs []api.Job) bool {
	for _, j := range jobs {
		if !j.State.Terminal() {
			return false
		}
	}
	return true
}

// sortRolloutChanges orders a rollout's changes as it runs them: env, then host.
func sortRolloutChanges(cs []api.Change) {
	sort.SliceStable(cs, func(i, k int) bool {
		if a, b := rolloutEnvRank(cs[i].Env), rolloutEnvRank(cs[k].Env); a != b {
			return a < b
		}
		return cs[i].Hostname < cs[k].Hostname
	})
}

// settle decides a change's state from its jobs. cancel tells whether PENDING jobs must be
// canceled; msg explains a failure.
func settle(jobs []api.Job) (state, msg string, cancel bool) {
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].Step < jobs[k].Step })
	started, done := false, 0
	for _, j := range jobs {
		if j.State != api.JobPending {
			started = true
		}
		if !j.State.Terminal() {
			continue
		}
		if j.State == api.JobSucceeded {
			done++
			continue
		}
		state = api.ChangeFailed
		switch j.State {
		case api.JobExpired:
			state = api.ChangeExpired
		case api.JobCanceled:
			state = api.ChangeCanceled
		}
		msg = fmt.Sprintf("step %d (%s) %s", j.Step, j.Type, j.State)
		if j.Message != "" {
			msg += ": " + j.Message
		}
		return state, msg, true
	}
	switch {
	case len(jobs) > 0 && done == len(jobs):
		return api.ChangeSucceeded, "", false
	case started:
		return api.ChangeRunning, "", false
	}
	return api.ChangePending, "", false
}

// stoppedMsg is the message of jobs canceled because the change ended.
func stoppedMsg(c string) string { return "change ended: " + c }

// changeBlocks reports whether job j of a change may not be claimed yet: an earlier step
// has not succeeded.
func changeBlocks(j api.Job, steps []api.Job) bool {
	for _, o := range steps {
		if o.Step < j.Step && o.State != api.JobSucceeded {
			return true
		}
	}
	return false
}
