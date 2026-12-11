package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func (m *Mem) CreateChange(_ context.Context, c api.Change, jobs []api.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkChange(c, jobs); err != nil {
		return err
	}
	m.putChange(c, jobs)
	return nil
}

// checkChange reports whether c can be added. m.mu must be held.
func (m *Mem) checkChange(c api.Change, jobs []api.Job) error {
	if _, ok := m.agents[c.AgentID]; !ok {
		return fmt.Errorf("%w: agent %s", ErrNotFound, c.AgentID)
	}
	if _, ok := m.changes[c.ID]; ok {
		return ErrConflict
	}
	for _, o := range m.changes {
		if o.AgentID == c.AgentID && !api.ChangeDone(o.State) {
			return fmt.Errorf("%w: %s has change %s that is not done", ErrConflict, c.Hostname, o.ID)
		}
	}
	for _, j := range jobs {
		if _, ok := m.jobs[j.ID]; ok {
			return ErrConflict
		}
	}
	return nil
}

func (m *Mem) putChange(c api.Change, jobs []api.Job) {
	c.Jobs = nil
	m.changes[c.ID] = &c
	for _, j := range jobs {
		j := j
		m.jobs[j.ID] = &j
	}
}

// rolloutBlocked applies the rollout rule to a step of change id. m.mu must be held.
func (m *Mem) rolloutBlocked(changeID string) bool {
	c := m.changes[changeID]
	if c == nil || c.RolloutID == "" {
		return false
	}
	r := m.rollouts[c.RolloutID]
	if r == nil {
		return false
	}
	var all []rolloutChange
	var self rolloutChange
	for _, o := range m.changes {
		if o.RolloutID != c.RolloutID {
			continue
		}
		jobs := m.changeJobs(o.ID)
		rc := rolloutChange{ID: o.ID, Env: o.Env, Started: jobsStarted(jobs), Done: api.ChangeDone(o.State) || jobsDone(jobs)}
		if o.ID == changeID {
			self = rc
		}
		all = append(all, rc)
	}
	return rolloutBlocks(self, r.MaxParallel, !r.NoEnvOrder, all)
}

func (m *Mem) CreateRollout(_ context.Context, r api.Rollout, changes []api.Change, jobs [][]api.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.rollouts[r.ID]; ok {
		return ErrConflict
	}
	seen := map[string]bool{}
	for i, c := range changes {
		if seen[c.AgentID] {
			return fmt.Errorf("%w: %s twice in the rollout", ErrConflict, c.Hostname)
		}
		seen[c.AgentID] = true
		if err := m.checkChange(c, jobs[i]); err != nil {
			return err
		}
	}
	r.Changes = nil
	m.rollouts[r.ID] = &r
	for i, c := range changes {
		c.RolloutID = r.ID
		for k := range jobs[i] {
			jobs[i][k].ChangeID = c.ID
		}
		m.putChange(c, jobs[i])
	}
	return nil
}

func (m *Mem) rolloutWithChanges(r *api.Rollout) api.Rollout {
	out := *r
	out.Changes = nil
	for _, c := range m.changes {
		if c.RolloutID == r.ID {
			out.Changes = append(out.Changes, m.withJobs(c))
		}
	}
	sortRolloutChanges(out.Changes)
	return out
}

func (m *Mem) GetRollout(_ context.Context, id string) (api.Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rollouts[id]
	if !ok {
		return api.Rollout{}, ErrNotFound
	}
	return m.rolloutWithChanges(r), nil
}

func (m *Mem) ListRollouts(_ context.Context, f RolloutFilter) ([]api.Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Rollout
	for _, r := range m.rollouts {
		if !f.Active || !api.RolloutDone(r.State) {
			out = append(out, m.rolloutWithChanges(r))
		}
	}
	sort.Slice(out, func(i, k int) bool {
		if !out[i].CreatedAt.Equal(out[k].CreatedAt) {
			return out[i].CreatedAt.After(out[k].CreatedAt)
		}
		return out[i].ID > out[k].ID
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *Mem) EndRollout(_ context.Context, id, state, message string, at time.Time) (api.Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rollouts[id]
	if !ok {
		return api.Rollout{}, ErrNotFound
	}
	if !api.RolloutDone(r.State) {
		t := at
		r.State, r.Message, r.FinishedAt = state, message, &t
	}
	return m.rolloutWithChanges(r), nil
}

// changeJobs returns the change's jobs by step. m.mu must be held.
func (m *Mem) changeJobs(id string) []api.Job {
	var out []api.Job
	for _, j := range m.jobs {
		if j.ChangeID == id {
			out = append(out, *j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Step < out[k].Step })
	return out
}

func (m *Mem) withJobs(c *api.Change) api.Change {
	out := *c
	out.Jobs = m.changeJobs(c.ID)
	return out
}

func (m *Mem) GetChange(_ context.Context, id string) (api.Change, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.changes[id]
	if !ok {
		return api.Change{}, ErrNotFound
	}
	return m.withJobs(c), nil
}

func (m *Mem) ListChanges(_ context.Context, f ChangeFilter) ([]api.Change, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Change
	for _, c := range m.changes {
		if (f.AgentID == "" || c.AgentID == f.AgentID) && (!f.Active || !api.ChangeDone(c.State)) {
			out = append(out, m.withJobs(c))
		}
	}
	sort.Slice(out, func(i, k int) bool {
		if !out[i].CreatedAt.Equal(out[k].CreatedAt) {
			return out[i].CreatedAt.After(out[k].CreatedAt)
		}
		return out[i].ID > out[k].ID
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *Mem) SettleChange(_ context.Context, id string, at time.Time) (api.Change, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.changes[id]
	if !ok {
		return api.Change{}, 0, ErrNotFound
	}
	if api.ChangeDone(c.State) {
		return m.withJobs(c), 0, nil
	}
	state, msg, cancel := settle(m.changeJobs(id))
	n := 0
	if cancel {
		n = m.cancelChangeJobs(id, stoppedMsg(msg), at)
	}
	m.setChangeState(c, state, msg, at)
	return m.withJobs(c), n, nil
}

func (m *Mem) StopChange(_ context.Context, id, state, message string, at time.Time) (api.Change, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.changes[id]
	if !ok {
		return api.Change{}, 0, ErrNotFound
	}
	if api.ChangeDone(c.State) {
		return m.withJobs(c), 0, nil
	}
	n := m.cancelChangeJobs(id, message, at)
	m.setChangeState(c, state, message, at)
	return m.withJobs(c), n, nil
}

func (m *Mem) cancelChangeJobs(id, message string, at time.Time) int {
	n := 0
	for _, j := range m.jobs {
		if j.ChangeID == id && j.State == api.JobPending {
			t := at
			j.State, j.Message, j.FinishedAt = api.JobCanceled, message, &t
			n++
		}
	}
	return n
}

func (m *Mem) setChangeState(c *api.Change, state, msg string, at time.Time) {
	c.State = state
	if msg != "" {
		c.Message = msg
	}
	if api.ChangeDone(state) {
		t := at
		c.FinishedAt = &t
	}
}

func (m *Mem) SetMaintWindow(_ context.Context, agentID, window string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[agentID]
	if !ok {
		return ErrNotFound
	}
	a.MaintWindow = window
	m.agents[agentID] = a
	return nil
}

func (m *Mem) SetAutoUpgrade(_ context.Context, agentID, mode string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[agentID]
	if !ok {
		return ErrNotFound
	}
	a.AutoUpgrade = mode
	m.agents[agentID] = a
	return nil
}

func (m *Mem) ListEnvAutoUpgrade(context.Context) ([]api.EnvAutoUpgrade, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.EnvAutoUpgrade{}
	for _, e := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
		if v, ok := m.envAuto[e]; ok {
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *Mem) SetEnvAutoUpgrade(_ context.Context, e api.EnvAutoUpgrade) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.UpdatedAt = e.UpdatedAt.UTC().Truncate(time.Microsecond)
	m.envAuto[e.Env] = e
	return nil
}

func (m *Mem) ListRecommendations(context.Context) ([]api.Recommendation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.Recommendation{}
	for _, r := range m.recs {
		if r.HaltedAt != nil {
			t := *r.HaltedAt
			r.HaltedAt = &t
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Program != out[j].Program {
			return out[i].Program < out[j].Program
		}
		return out[i].Repo < out[j].Repo
	})
	return out, nil
}

func (m *Mem) PutRecommendation(_ context.Context, r api.Recommendation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.SetAt = r.SetAt.UTC().Truncate(time.Microsecond)
	if r.HaltedAt != nil {
		t := r.HaltedAt.UTC().Truncate(time.Microsecond)
		r.HaltedAt = &t
	}
	m.recs[[2]string{r.Program, r.Repo}] = r
	return nil
}

func (m *Mem) DeleteRecommendation(_ context.Context, program, repo string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{program, repo}
	if _, ok := m.recs[k]; !ok {
		return ErrNotFound
	}
	delete(m.recs, k)
	return nil
}

func (m *Mem) HaltRecommendation(_ context.Context, program, repo, version, reason string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{program, repo}
	r, ok := m.recs[k]
	if !ok || r.Version != version || r.HaltedAt != nil {
		return false, nil
	}
	t := at.UTC().Truncate(time.Microsecond)
	r.HaltedAt, r.HaltReason = &t, reason
	m.recs[k] = r
	return true, nil
}
