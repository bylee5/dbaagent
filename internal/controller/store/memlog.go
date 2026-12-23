package store

import (
	"context"
	"slices"
	"sort"

	"github.com/bylee5/dbaagent/internal/api"
)

type memLog struct {
	policies map[[2]string]api.LogPolicy
	status   map[string][]api.LogStatus // by agent ID
}

func (m *Mem) logs() *memLog {
	if m.lg == nil {
		m.lg = &memLog{policies: map[[2]string]api.LogPolicy{}, status: map[string][]api.LogStatus{}}
	}
	return m.lg
}

func cloneLogPolicy(p api.LogPolicy) api.LogPolicy {
	p.Sources = slices.Clone(p.Sources)
	if len(p.Sources) == 0 {
		p.Sources = nil
	}
	p.UpdatedAt, p.Builtin = p.UpdatedAt.UTC(), false
	return p
}

func (m *Mem) PutLogPolicy(_ context.Context, p api.LogPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs().policies[[2]string{string(p.Env), p.Hostname}] = cloneLogPolicy(p)
	return nil
}

func (m *Mem) GetLogPolicy(_ context.Context, env api.Env, hostname string) (api.LogPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.logs().policies[[2]string{string(env), hostname}]
	if !ok {
		return p, ErrNotFound
	}
	return cloneLogPolicy(p), nil
}

func (m *Mem) ListLogPolicies(_ context.Context) ([]api.LogPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.LogPolicy
	for _, p := range m.logs().policies {
		out = append(out, cloneLogPolicy(p))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return out[i].Env < out[j].Env
		}
		return out[i].Hostname < out[j].Hostname
	})
	return out, nil
}

func cloneLogStatus(s api.LogStatus) api.LogStatus {
	s.Cursor = slices.Clone(s.Cursor)
	if len(s.Cursor) == 0 {
		s.Cursor = nil
	}
	if s.LastSentAt != nil {
		t := ut(*s.LastSentAt)
		s.LastSentAt = &t
	}
	s.UpdatedAt = ut(s.UpdatedAt)
	return s
}

func (m *Mem) PutLogStatus(_ context.Context, sts []api.LogStatus, agentID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.LogStatus, 0, len(sts))
	for _, s := range sts {
		out = append(out, cloneLogStatus(s))
	}
	m.logs().status[agentID] = out
	return nil
}

func (m *Mem) ListLogStatus(_ context.Context, hostname string) ([]api.LogStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.LogStatus
	for _, sts := range m.logs().status {
		for _, s := range sts {
			if hostname == "" || s.Hostname == hostname {
				out = append(out, cloneLogStatus(s))
			}
		}
	}
	sortLogStatus(out)
	return out, nil
}

func sortLogStatus(out []api.LogStatus) {
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Env != b.Env {
			return a.Env < b.Env
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.AgentID < b.AgentID
	})
}
