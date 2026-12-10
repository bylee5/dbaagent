package store

import (
	"context"
	"sort"
	"time"
)

func (m *Mem) CreateWebUser(_ context.Context, u WebUser) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.webU[u.User]; ok {
		return ErrConflict
	}
	m.webU[u.User] = &u
	return nil
}

func (m *Mem) GetWebUser(_ context.Context, user string) (WebUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.webU[user]
	if !ok {
		return WebUser{}, ErrNotFound
	}
	return *u, nil
}

func (m *Mem) ListWebUsers(_ context.Context) ([]WebUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]WebUser, 0, len(m.webU))
	for _, u := range m.webU {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User < out[j].User })
	return out, nil
}

// webUser runs fn on the stored user under the lock.
func (m *Mem) webUser(user string, fn func(u *WebUser) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.webU[user]
	if !ok {
		return ErrNotFound
	}
	return fn(u)
}

func (m *Mem) SetWebPassword(_ context.Context, user, hash string, mustChange bool, at time.Time) error {
	return m.webUser(user, func(u *WebUser) error {
		u.PasswordHash, u.MustChangePassword = hash, mustChange
		u.FailedCount, u.LockedUntil, u.UpdatedAt = 0, nil, at
		return nil
	})
}

func (m *Mem) SetWebTOTP(_ context.Context, user, keyID string, wrapped, cipher []byte, at time.Time) error {
	return m.webUser(user, func(u *WebUser) error {
		if cipher == nil {
			keyID, wrapped = "", nil
		}
		u.TOTPKeyID, u.TOTPWrapped, u.TOTPCipher, u.TOTPLastStep, u.UpdatedAt = keyID, wrapped, cipher, 0, at
		return nil
	})
}

func (m *Mem) SetWebUserDisabled(_ context.Context, user string, disabled bool, at time.Time) error {
	return m.webUser(user, func(u *WebUser) error {
		u.Disabled, u.UpdatedAt = disabled, at
		return nil
	})
}

func (m *Mem) WebLoginFailed(_ context.Context, user string, at time.Time, max int, lockFor time.Duration) (WebUser, error) {
	var out WebUser
	err := m.webUser(user, func(u *WebUser) error {
		u.FailedCount++
		if u.FailedCount >= max {
			until := at.Add(lockFor)
			u.LockedUntil, u.FailedCount = &until, 0
		}
		out = *u
		return nil
	})
	return out, err
}

func (m *Mem) WebLoginSucceeded(_ context.Context, user string, step int64, at time.Time) error {
	return m.webUser(user, func(u *WebUser) error {
		if step > 0 {
			if step <= u.TOTPLastStep {
				return ErrConflict
			}
			u.TOTPLastStep = step
		}
		u.FailedCount, u.LastLoginAt = 0, &at
		return nil
	})
}

func (m *Mem) CreateWebSession(_ context.Context, s WebSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.webS[s.IDHash]; ok {
		return ErrConflict
	}
	m.webS[s.IDHash] = s
	return nil
}

func (m *Mem) GetWebSession(_ context.Context, idHash string) (WebSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.webS[idHash]
	if !ok {
		return WebSession{}, ErrNotFound
	}
	return s, nil
}

func (m *Mem) TouchWebSession(_ context.Context, idHash string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.webS[idHash]
	if !ok {
		return ErrNotFound
	}
	s.LastSeen = at
	m.webS[idHash] = s
	return nil
}

func (m *Mem) DeleteWebSession(_ context.Context, idHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.webS, idHash)
	return nil
}

func (m *Mem) DeleteWebSessions(_ context.Context, user string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, s := range m.webS {
		if s.User == user {
			delete(m.webS, k)
			n++
		}
	}
	return n, nil
}

func (m *Mem) DeleteExpiredWebSessions(_ context.Context, now, idleCutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, s := range m.webS {
		if !now.Before(s.ExpiresAt) || s.LastSeen.Before(idleCutoff) {
			delete(m.webS, k)
			n++
		}
	}
	return n, nil
}

func (m *Mem) CountWebSessions(_ context.Context, now time.Time) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for _, s := range m.webS {
		if now.Before(s.ExpiresAt) && s.Stage == SessionFull {
			out[s.User]++
		}
	}
	return out, nil
}
