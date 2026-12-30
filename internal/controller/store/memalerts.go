package store

import (
	"context"
	"sort"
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
	for i := range m.sums {
		if m.sums[i].ID != 0 && m.sums[i].At.Before(before) {
			m.sums[i] = api.AlertSummary{}
		}
	}
	return n, nil
}

func (m *Mem) GetAlert(_ context.Context, id int64) (api.AlertRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id < 1 || id > int64(len(m.alerts)) || m.alerts[id-1].ID != id {
		return api.AlertRecord{}, ErrNotFound
	}
	a := m.alerts[id-1]
	if a.DoneAt != nil {
		t := *a.DoneAt
		a.DoneAt = &t
	}
	return a, nil
}

func (m *Mem) SetAlertThread(_ context.Context, id int64, channel, ts string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id < 1 || id > int64(len(m.alerts)) || m.alerts[id-1].ID != id {
		return ErrNotFound
	}
	m.alerts[id-1].SlackChannel, m.alerts[id-1].SlackTS = channel, ts
	return nil
}

func (m *Mem) AddAlertSummary(_ context.Context, s api.AlertSummary) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.ID = int64(len(m.sums) + 1)
	s.At = s.At.UTC()
	m.sums = append(m.sums, s)
	return s.ID, nil
}

func (m *Mem) FinishAlertSummary(_ context.Context, s api.AlertSummary) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.ID < 1 || s.ID > int64(len(m.sums)) || m.sums[s.ID-1].ID != s.ID {
		return ErrNotFound
	}
	c := &m.sums[s.ID-1]
	c.Status, c.Model, c.Prompt, c.Response, c.Error = s.Status, s.Model, s.Prompt, alertText(s.Response, 60000), alertText(s.Error, 500)
	c.InputBytes, c.InputTokens, c.OutputTokens, c.Posted = s.InputBytes, s.InputTokens, s.OutputTokens, s.Posted
	if s.DoneAt != nil {
		t := s.DoneAt.UTC()
		c.DoneAt = &t
	}
	return nil
}

func (m *Mem) ListAlertSummaries(_ context.Context, alertID int64) ([]api.AlertSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.AlertSummary{}
	for _, s := range m.sums {
		if s.ID != 0 && s.AlertID == alertID {
			if s.DoneAt != nil {
				t := *s.DoneAt
				s.DoneAt = &t
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// ---------- alert rules (DESIGN 9.7) ----------

func (m *Mem) ListAlertRules(_ context.Context) ([]api.AlertRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.AlertRule{}
	for _, r := range m.alertRules {
		if r.RepeatSec != nil {
			v := *r.RepeatSec
			r.RepeatSec = &v
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return out[i].Env < out[j].Env
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}

func (m *Mem) PutAlertRule(_ context.Context, r api.AlertRule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.alertRules == nil {
		m.alertRules = map[[2]string]api.AlertRule{}
	}
	if r.RepeatSec != nil {
		v := *r.RepeatSec
		r.RepeatSec = &v
	}
	r.UpdatedAt = r.UpdatedAt.UTC()
	m.alertRules[[2]string{r.Env, r.Kind}] = r
	return nil
}

func (m *Mem) DeleteAlertRule(_ context.Context, env, kind string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{env, kind}
	if _, ok := m.alertRules[k]; !ok {
		return ErrNotFound
	}
	delete(m.alertRules, k)
	return nil
}
