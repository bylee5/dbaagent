package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The in-memory conf store keeps its maps next to Mem's under the same lock; they are made on
// first use so NewMem stays as it is.

type memConf struct {
	policies map[string]api.ConfPolicy
	copies   map[string]api.ConfCopy
	sets     map[string]api.ConfSet
}

func (m *Mem) conf() *memConf {
	if m.cf == nil {
		m.cf = &memConf{policies: map[string]api.ConfPolicy{}, copies: map[string]api.ConfCopy{}, sets: map[string]api.ConfSet{}}
	}
	return m.cf
}

func (m *Mem) PutConfPolicy(_ context.Context, p api.ConfPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.UpdatedAt, p.Builtin = p.UpdatedAt.UTC(), false
	p.Off, p.ExtraPaths, p.ExtraKeys = clone(p.Off), clone(p.ExtraPaths), clone(p.ExtraKeys)
	if len(p.Files) == 0 {
		p.Files = nil
	} else {
		p.Files = append([]api.ConfFileRule(nil), p.Files...)
	}
	m.conf().policies[p.Hostname] = p
	return nil
}

func (m *Mem) GetConfPolicy(_ context.Context, hostname string) (api.ConfPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.conf().policies[hostname]
	if !ok {
		return p, ErrNotFound
	}
	return p, nil
}

func (m *Mem) ListConfPolicies(_ context.Context) ([]api.ConfPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.ConfPolicy
	for _, p := range m.conf().policies {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return out[i].Env < out[j].Env
		}
		return out[i].Hostname < out[j].Hostname
	})
	return out, nil
}

func (m *Mem) PutConfCopy(_ context.Context, c api.ConfCopy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c.DetectedAt = c.DetectedAt.UTC()
	if c.Location == "" {
		c.Location = api.LocationS3
	}
	if c.Snapshot != nil {
		s := *c.Snapshot
		c.Snapshot = &s
	}
	m.conf().copies[c.Key] = c
	return nil
}

func (m *Mem) ListConfCopies(_ context.Context, f ConfCopyFilter) ([]api.ConfCopy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.ConfCopy
	for _, c := range m.conf().copies {
		if (f.Hostname != "" && c.Hostname != f.Hostname) || (f.SetID != "" && c.SetID != f.SetID) ||
			(f.Kind != "" && c.Kind != f.Kind) || (f.Live && c.DeletedAt != nil) || (f.Path != "" && c.Path != f.Path) || (f.Local && !c.HasLocal()) {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DetectedAt.Equal(out[j].DetectedAt) {
			return out[i].DetectedAt.After(out[j].DetectedAt)
		}
		return out[i].Key > out[j].Key
	})
	if n := limitOf(f.Limit); len(out) > n && !f.All {
		out = out[:n]
	}
	return out, nil
}

func (m *Mem) GetConfCopy(_ context.Context, key string) (api.ConfCopy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.conf().copies[key]
	if !ok {
		return c, ErrNotFound
	}
	return c, nil
}

func (m *Mem) MarkConfCopiesGone(_ context.Context, keys []string, location string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	at = at.UTC()
	for _, k := range keys {
		c, ok := m.conf().copies[k]
		if !ok || c.DeletedAt != nil {
			continue
		}
		switch {
		case c.Location == api.LocationBoth && location == api.LocationLocal:
			c.Location = api.LocationS3
		case c.Location == api.LocationBoth:
			c.Location = api.LocationLocal
		case c.Location == location:
			c.DeletedAt = &at
		}
		if location == api.LocationLocal {
			c.Snapshot = nil
		}
		m.conf().copies[k] = c
	}
	return nil
}

func (m *Mem) MarkConfCopiesDeleted(_ context.Context, keys []string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	at = at.UTC()
	for _, k := range keys {
		if c, ok := m.conf().copies[k]; ok && c.DeletedAt == nil {
			c.DeletedAt = &at
			m.conf().copies[k] = c
		}
	}
	return nil
}

func (m *Mem) CreateConfSet(_ context.Context, cs api.ConfSet) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.conf().sets[cs.ID]; ok {
		return fmt.Errorf("%w: file backup %s exists", ErrConflict, cs.ID)
	}
	cs.CreatedAt, cs.Copies = cs.CreatedAt.UTC(), nil
	m.conf().sets[cs.ID] = cs
	return nil
}

func (m *Mem) GetConfSet(_ context.Context, id string) (api.ConfSet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cs, ok := m.conf().sets[id]
	if !ok {
		return cs, ErrNotFound
	}
	return cs, nil
}

func (m *Mem) ListConfSets(_ context.Context, f ConfSetFilter) ([]api.ConfSet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.ConfSet
	for _, cs := range m.conf().sets {
		if (f.Hostname != "" && cs.Hostname != f.Hostname) || (f.Env != "" && cs.Env != f.Env) || (f.Live && cs.DeletedAt != nil) {
			continue
		}
		out = append(out, cs)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if n := limitOf(f.Limit); len(out) > n {
		out = out[:n]
	}
	return out, nil
}

func (m *Mem) MarkConfSetDeleted(_ context.Context, id, by string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cs, ok := m.conf().sets[id]
	switch {
	case !ok:
		return ErrNotFound
	case cs.DeletedAt != nil:
		return fmt.Errorf("%w: file backup %s is deleted already", ErrConflict, id)
	}
	at = at.UTC()
	cs.DeletedAt, cs.DeletedBy = &at, by
	m.conf().sets[id] = cs
	return nil
}

func clone(xs []string) []string {
	if len(xs) == 0 {
		return nil
	}
	return append([]string(nil), xs...)
}
