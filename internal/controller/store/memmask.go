package store

import (
	"context"
	"slices"
	"sort"

	"github.com/bylee5/dbaagent/internal/api"
)

func cloneMaskSet(s api.MaskSet) api.MaskSet {
	s.Rules = slices.Clone(s.Rules)
	return s
}

func (m *Mem) PutMaskSet(_ context.Context, s api.MaskSet) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.masks == nil {
		m.masks = map[string]api.MaskSet{}
	}
	s = cloneMaskSet(s)
	s.UpdatedAt = s.UpdatedAt.UTC()
	m.masks[s.Name] = s
	return nil
}

func (m *Mem) GetMaskSet(_ context.Context, name string) (api.MaskSet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.masks[name]
	if !ok {
		return s, ErrNotFound
	}
	return cloneMaskSet(s), nil
}

func (m *Mem) ListMaskSets(_ context.Context) ([]api.MaskSet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.MaskSet
	for _, s := range m.masks {
		out = append(out, cloneMaskSet(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Mem) DeleteMaskSet(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.masks[name]; !ok {
		return ErrNotFound
	}
	delete(m.masks, name)
	return nil
}
