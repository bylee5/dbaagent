package store

import (
	"context"
	"time"
)

// WebUser is a web UI account (docs/webui.md 4.1, 8). User is the operator's OS user name,
// so roles (user_roles) and the audit log are shared with dbactl (D19).
type WebUser struct {
	User               string
	PasswordHash       string // argon2id (webauth.HashPassword)
	MustChangePassword bool
	// TOTP secret sealed by the vault like an escrowed secret; TOTPCipher nil: not enrolled.
	TOTPKeyID    string
	TOTPWrapped  []byte
	TOTPCipher   []byte
	TOTPLastStep int64 // last accepted step; a code is never accepted twice
	FailedCount  int
	LockedUntil  *time.Time
	Disabled     bool
	CreatedBy    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	LastLoginAt  *time.Time
}

// Enrolled reports whether the user has registered an authenticator.
func (u WebUser) Enrolled() bool { return len(u.TOTPCipher) > 0 }

// Locked reports whether failed logins lock the account at now.
func (u WebUser) Locked(now time.Time) bool {
	return u.LockedUntil != nil && now.Before(*u.LockedUntil)
}

// TOTPRecord presents a user's sealed TOTP secret as a SecretRecord, so the vault's AAD and
// master key rotation treat it like any other secret.
func TOTPRecord(u WebUser) SecretRecord {
	return SecretRecord{AgentID: "web:" + u.User, Name: "totp", Version: 1, KeyID: u.TOTPKeyID,
		WrappedDEK: u.TOTPWrapped, Ciphertext: u.TOTPCipher}
}

// Web session stages.
const (
	SessionPartial = "partial" // password checked; only TOTP, enrollment and password change
	SessionFull    = "full"
)

// WebSession is a login; only the SHA-256 of the cookie value is stored.
type WebSession struct {
	IDHash    string
	User      string
	Stage     string
	CSRF      string // token echoed in X-CSRF-Token on state-changing requests
	CreatedAt time.Time
	LastSeen  time.Time
	ExpiresAt time.Time // absolute limit
	IP        string
	UserAgent string
}

// WebStore keeps web accounts and sessions.
type WebStore interface {
	// CreateWebUser fails with ErrConflict if the user exists.
	CreateWebUser(ctx context.Context, u WebUser) error
	GetWebUser(ctx context.Context, user string) (WebUser, error)
	ListWebUsers(ctx context.Context) ([]WebUser, error)
	// SetWebPassword replaces the hash and clears failures and any lock.
	SetWebPassword(ctx context.Context, user, hash string, mustChange bool, at time.Time) error
	// SetWebTOTP stores a sealed secret (cipher nil clears it) and resets the last step.
	SetWebTOTP(ctx context.Context, user, keyID string, wrapped, cipher []byte, at time.Time) error
	SetWebUserDisabled(ctx context.Context, user string, disabled bool, at time.Time) error
	// WebLoginFailed counts a failure; the max-th failure in a row locks the account for
	// lockFor and restarts the count. It returns the updated user.
	WebLoginFailed(ctx context.Context, user string, at time.Time, max int, lockFor time.Duration) (WebUser, error)
	// WebLoginSucceeded clears failures and records the login. A step > 0 must be after the
	// stored last step (ErrConflict otherwise: the code was already used) and becomes it.
	WebLoginSucceeded(ctx context.Context, user string, step int64, at time.Time) error

	CreateWebSession(ctx context.Context, s WebSession) error
	GetWebSession(ctx context.Context, idHash string) (WebSession, error)
	TouchWebSession(ctx context.Context, idHash string, at time.Time) error
	DeleteWebSession(ctx context.Context, idHash string) error
	// DeleteWebSessions ends every session of user.
	DeleteWebSessions(ctx context.Context, user string) (int, error)
	// DeleteExpiredWebSessions removes sessions past expires_at or idle since before idleCutoff.
	DeleteExpiredWebSessions(ctx context.Context, now, idleCutoff time.Time) (int, error)
	// CountWebSessions counts live sessions per user.
	CountWebSessions(ctx context.Context, now time.Time) (map[string]int, error)
}
