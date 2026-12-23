package store

import (
	"context"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

type memLogExport struct {
	jobLog  [][2]any // (job id, event index) in the order the events came: their sequence
	cursors map[string]string
	leaseAt time.Time
	auth    []api.LogAuthException
	authSeq int64
}

func (m *Mem) logExport() *memLogExport {
	if m.le == nil {
		m.le = &memLogExport{cursors: map[string]string{}}
	}
	return m.le
}

func (m *Mem) ListLogExport(_ context.Context, kind, pos string, limit int) ([]api.LogEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit = exportLimit(limit)
	var out []api.LogEvent
	switch kind {
	case api.LogEventJob, api.LogEventAudit, api.LogEventAlert:
		after, err := parseIDPos(pos)
		if err != nil {
			return nil, err
		}
		switch kind {
		case api.LogEventJob:
			for i := after; i < int64(len(m.logExport().jobLog)) && len(out) < limit; i++ {
				ref := m.le.jobLog[i]
				j, ok := m.jobs[ref[0].(string)]
				if !ok {
					continue
				}
				out = append(out, jobEvent(*j, i+1, m.events[j.ID][ref[1].(int)]))
			}
		case api.LogEventAudit:
			for i := after; i < int64(len(m.audit)) && len(out) < limit; i++ {
				out = append(out, auditEvent(m.audit[i]))
			}
		case api.LogEventAlert:
			for i := after; i < int64(len(m.alerts)) && len(out) < limit; i++ {
				out = append(out, alertEvent(m.alerts[i]))
			}
		}
		return out, nil
	case api.LogEventConfChange, api.LogEventDiag:
		at, key, err := ParseLogExportTimePos(pos)
		if err != nil {
			return nil, err
		}
		var all []api.LogEvent
		if kind == api.LogEventConfChange {
			for _, c := range m.conf().copies {
				if c.Change != "" {
					all = append(all, confEvent(c))
				}
			}
		} else {
			for _, d := range m.diag().captures {
				all = append(all, diagEvent(d))
			}
		}
		sort.Slice(all, func(i, j int) bool { return all[i].Pos < all[j].Pos })
		for _, e := range all {
			t, k, _ := ParseLogExportTimePos(e.Pos)
			if t.Before(at) || (t.Equal(at) && k <= key) {
				continue
			}
			if out = append(out, e); len(out) == limit {
				break
			}
		}
		return out, nil
	}
	return nil, ErrNotFound
}

func (m *Mem) GetLogExportCursor(_ context.Context, kind string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.logExport().cursors[kind]
	if !ok {
		return "", ErrNotFound
	}
	return p, nil
}

func (m *Mem) PutLogExportCursor(_ context.Context, kind, pos string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logExport().cursors[kind] = pos
	return nil
}

func (m *Mem) ClaimLogExport(_ context.Context, owner string, now time.Time, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	le := m.logExport()
	cur, ok := le.cursors[logExportLease]
	if ok && cur != owner && now.Before(le.leaseAt.Add(ttl)) {
		return false, nil
	}
	le.cursors[logExportLease], le.leaseAt = owner, now
	return true, nil
}

func (m *Mem) AddLogAuthException(_ context.Context, e api.LogAuthException) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	le := m.logExport()
	le.authSeq++
	e.ID, e.ExpiresAt, e.UpdatedAt = le.authSeq, e.ExpiresAt.UTC(), e.UpdatedAt.UTC()
	le.auth = append(le.auth, e)
	return e.ID, nil
}

func (m *Mem) ListLogAuthExceptions(_ context.Context) ([]api.LogAuthException, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.LogAuthException{}, m.logExport().auth...), nil
}

func (m *Mem) DeleteLogAuthException(_ context.Context, id int64) (api.LogAuthException, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	le := m.logExport()
	for i, e := range le.auth {
		if e.ID == id {
			le.auth = append(le.auth[:i], le.auth[i+1:]...)
			return e, nil
		}
	}
	return api.LogAuthException{}, ErrNotFound
}
