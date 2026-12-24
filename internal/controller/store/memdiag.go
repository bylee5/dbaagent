package store

import (
	"context"
	"slices"
	"sort"

	"github.com/bylee5/dbaagent/internal/api"
)

type memDiag struct {
	policies map[[3]string]api.DiagPolicy
}

func (m *Mem) diag() *memDiag {
	if m.dg == nil {
		m.dg = &memDiag{policies: map[[3]string]api.DiagPolicy{}}
	}
	return m.dg
}

func cloneDiagPolicy(p api.DiagPolicy) api.DiagPolicy {
	p.Triggers = slices.Clone(p.Triggers)
	if len(p.Triggers) == 0 {
		p.Triggers = nil
	}
	return p
}

func (m *Mem) PutDiagPolicy(_ context.Context, p api.DiagPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = cloneDiagPolicy(p)
	p.UpdatedAt, p.Builtin = p.UpdatedAt.UTC(), false
	m.diag().policies[[3]string{string(p.Env), p.Hostname, p.Engine}] = p
	return nil
}

func (m *Mem) GetDiagPolicy(_ context.Context, env api.Env, hostname, engine string) (api.DiagPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.diag().policies[[3]string{string(env), hostname, engine}]
	if !ok {
		return p, ErrNotFound
	}
	return cloneDiagPolicy(p), nil
}

func (m *Mem) ListDiagPolicies(_ context.Context) ([]api.DiagPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.DiagPolicy
	for _, p := range m.diag().policies {
		out = append(out, cloneDiagPolicy(p))
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Env != b.Env {
			return a.Env < b.Env
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Engine < b.Engine
	})
	return out, nil
}
