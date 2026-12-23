package store

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

type memLogRemote struct {
	sources    map[string]api.LogSource
	hostMap    map[string]api.LogHostMap
	collectors map[string]api.LogCollector
	cursors    map[string]api.LogCursor
}

func (m *Mem) logRemote() *memLogRemote {
	if m.lr == nil {
		m.lr = &memLogRemote{sources: map[string]api.LogSource{}, hostMap: map[string]api.LogHostMap{},
			collectors: map[string]api.LogCollector{}, cursors: map[string]api.LogCursor{}}
	}
	return m.lr
}

func cloneLogSource(s api.LogSource) api.LogSource {
	s.Location.Groups = slices.Clone(s.Location.Groups)
	s.Location.Engines = slices.Clone(s.Location.Engines)
	s.Location.Types = maps.Clone(s.Location.Types)
	if s.StartAt != nil {
		t := ut(*s.StartAt)
		s.StartAt = &t
	}
	s.UpdatedAt, s.Collector = ut(s.UpdatedAt), ""
	return s
}

func (m *Mem) PutLogSource(_ context.Context, s api.LogSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logRemote().sources[s.Name] = cloneLogSource(s)
	return nil
}

func (m *Mem) GetLogSource(_ context.Context, name string) (api.LogSource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.logRemote().sources[name]
	if !ok {
		return s, ErrNotFound
	}
	return cloneLogSource(s), nil
}

func (m *Mem) ListLogSources(_ context.Context) ([]api.LogSource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.LogSource
	for _, s := range m.logRemote().sources {
		out = append(out, cloneLogSource(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Mem) DeleteLogSource(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.logRemote().sources[name]; !ok {
		return ErrNotFound
	}
	delete(m.lr.sources, name)
	return nil
}

func (m *Mem) PutLogHostMap(_ context.Context, h api.LogHostMap) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h.UpdatedAt = ut(h.UpdatedAt)
	m.logRemote().hostMap[h.Hostname] = h
	return nil
}

func (m *Mem) GetLogHostMap(_ context.Context, hostname string) (api.LogHostMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.logRemote().hostMap[hostname]
	if !ok {
		return h, ErrNotFound
	}
	return h, nil
}

func (m *Mem) ListLogHostMap(_ context.Context) ([]api.LogHostMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := slices.Collect(maps.Values(m.logRemote().hostMap))
	sort.Slice(out, func(i, j int) bool { return out[i].Hostname < out[j].Hostname })
	return out, nil
}

func (m *Mem) DeleteLogHostMap(_ context.Context, hostname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.logRemote().hostMap[hostname]; !ok {
		return ErrNotFound
	}
	delete(m.lr.hostMap, hostname)
	return nil
}

func (m *Mem) PutLogCollector(_ context.Context, c api.LogCollector) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c.UpdatedAt = ut(c.UpdatedAt)
	m.logRemote().collectors[c.AgentID] = c
	return nil
}

func (m *Mem) ListLogCollectors(_ context.Context) ([]api.LogCollector, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := slices.Collect(maps.Values(m.logRemote().collectors))
	sort.Slice(out, func(i, j int) bool { return out[i].Hostname < out[j].Hostname })
	return out, nil
}

func (m *Mem) DeleteLogCollector(_ context.Context, agentID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.logRemote().collectors[agentID]; !ok {
		return ErrNotFound
	}
	delete(m.lr.collectors, agentID)
	return nil
}

func (m *Mem) PutLogCursors(_ context.Context, cs []api.LogCursor) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range cs {
		c.Cursor, c.UpdatedAt = json.RawMessage(slices.Clone(c.Cursor)), ut(c.UpdatedAt)
		m.logRemote().cursors[c.Source] = c
	}
	return nil
}

func (m *Mem) ListLogCursors(_ context.Context, prefix string) ([]api.LogCursor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.LogCursor
	for k, c := range m.logRemote().cursors {
		if strings.HasPrefix(k, prefix) {
			c.Cursor = slices.Clone(c.Cursor)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out, nil
}

func (m *Mem) DeleteLogCursors(_ context.Context, prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.logRemote().cursors {
		if strings.HasPrefix(k, prefix) {
			delete(m.lr.cursors, k)
		}
	}
	return nil
}
