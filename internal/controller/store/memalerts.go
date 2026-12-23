package store

import (
	"context"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func (m *Mem) AddAlert(_ context.Context, a api.AlertRecord) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a.ID = int64(len(m.alerts) + 1)
	a.At = a.At.UTC()
	a.Text, a.Error = alertText(a.Text, 4000), alertText(a.Error, 500)
	m.alerts = append(m.alerts, a)
	return a.ID, nil
}

func (m *Mem) FinishAlert(_ context.Context, id int64, status, channel string, attempts int, errText string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id < 1 || id > int64(len(m.alerts)) || m.alerts[id-1].ID != id {
		return ErrNotFound
	}
	a := &m.alerts[id-1]
	at = at.UTC()
	a.Status, a.Channel, a.Attempts, a.Error, a.DoneAt = status, channel, attempts, alertText(errText, 500), &at
	return nil
}

func (m *Mem) ListAlerts(_ context.Context, f AlertFilter) ([]api.AlertRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := auditLimit(f.Limit)
	out := []api.AlertRecord{}
	for i := len(m.alerts) - 1; i >= 0 && len(out) < limit; i-- {
		a := m.alerts[i]
		switch {
		case a.ID == 0, // purged
			f.BeforeID > 0 && a.ID >= f.BeforeID,
			f.Env != "" && a.Env != f.Env,
			f.Global && a.Env != "",
			f.Severity != "" && a.Severity != f.Severity,
			f.Status != "" && a.Status != f.Status,
			f.Text != "" && !strings.Contains(strings.ToLower(a.Text), strings.ToLower(f.Text)),
			!f.Since.IsZero() && a.At.Before(f.Since),
			!f.Until.IsZero() && !a.At.Before(f.Until):
			continue
		}
		if a.DoneAt != nil {
			t := *a.DoneAt
			a.DoneAt = &t
		}
		out = append(out, a)
	}
	return out, nil
}

func (m *Mem) PurgeAlerts(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for i := range m.alerts {
		if m.alerts[i].ID != 0 && m.alerts[i].At.Before(before) {
			m.alerts[i] = api.AlertRecord{} // keep the slice index = ID - 1
			n++
		}
	}
	return n, nil
}
