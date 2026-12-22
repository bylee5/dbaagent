package store

import (
	"context"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

type memDiag struct {
	policies map[[3]string]api.DiagPolicy
	captures map[string]api.DiagCapture
	blobs    map[string][]byte
}

func (m *Mem) diag() *memDiag {
	if m.dg == nil {
		m.dg = &memDiag{policies: map[[3]string]api.DiagPolicy{}, captures: map[string]api.DiagCapture{}, blobs: map[string][]byte{}}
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

func cloneDiagCapture(d api.DiagCapture) api.DiagCapture {
	d.Data = nil
	if len(d.Values) == 0 {
		d.Values = nil
	} else {
		d.Values = maps.Clone(d.Values)
	}
	d.Files, d.Dropped, d.Errors = slices.Clone(d.Files), slices.Clone(d.Dropped), slices.Clone(d.Errors)
	if len(d.Files) == 0 {
		d.Files = nil
	}
	if len(d.Dropped) == 0 {
		d.Dropped = nil
	}
	if len(d.Errors) == 0 {
		d.Errors = nil
	}
	if d.DeletedAt != nil {
		t := d.DeletedAt.UTC()
		d.DeletedAt = &t
	}
	d.StartedAt, d.FinishedAt, d.RecordedAt = d.StartedAt.UTC(), d.FinishedAt.UTC(), d.RecordedAt.UTC()
	return d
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

func (m *Mem) CreateDiagCapture(_ context.Context, d api.DiagCapture, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dg := m.diag()
	if _, ok := dg.captures[d.ID]; ok {
		return ErrConflict
	}
	dg.captures[d.ID] = cloneDiagCapture(d)
	if data != nil {
		dg.blobs[d.ID] = slices.Clone(data)
	}
	return nil
}

func (m *Mem) GetDiagCapture(_ context.Context, id string) (api.DiagCapture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.diag().captures[id]
	if !ok {
		return d, ErrNotFound
	}
	return cloneDiagCapture(d), nil
}

func (m *Mem) ListDiagCaptures(_ context.Context, f DiagFilter) ([]api.DiagCapture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.DiagCapture
	for _, d := range m.diag().captures {
		switch {
		case f.Env != "" && d.Env != f.Env, f.Hostname != "" && d.Hostname != f.Hostname,
			f.Engine != "" && d.Engine != f.Engine, f.Trigger != "" && d.Trigger != f.Trigger,
			f.Status != "" && d.Status != f.Status,
			!f.Since.IsZero() && d.StartedAt.Before(f.Since), !f.Until.IsZero() && !d.StartedAt.Before(f.Until):
			continue
		}
		out = append(out, cloneDiagCapture(d))
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.StartedAt.Equal(b.StartedAt) {
			return a.StartedAt.After(b.StartedAt) != f.Oldest
		}
		return (a.ID > b.ID) != f.Oldest
	})
	if n := limitOf(f.Limit); len(out) > n {
		out = out[:n]
	}
	return out, nil
}

func (m *Mem) GetDiagBlob(_ context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.diag().blobs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return slices.Clone(b), nil
}

func (m *Mem) DeleteDiagBlob(_ context.Context, id, message string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dg := m.diag()
	d, ok := dg.captures[id]
	if !ok {
		return ErrNotFound
	}
	if _, ok := dg.blobs[id]; !ok || d.Status != api.DiagOK {
		return ErrConflict
	}
	delete(dg.blobs, id)
	t := at.UTC()
	d.Status, d.Message, d.DeletedAt = api.DiagDeleted, message, &t
	dg.captures[id] = d
	return nil
}

func (m *Mem) DeleteDiagCapture(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.diag().captures, id)
	delete(m.diag().blobs, id)
	return nil
}

func (m *Mem) DiagBlobBytes(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, d := range m.diag().captures {
		if _, ok := m.diag().blobs[id]; ok {
			n += d.Size
		}
	}
	return n, nil
}
