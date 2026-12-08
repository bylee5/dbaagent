// Package store defines the controller's persistence interface.
// memstore.go is the in-memory implementation used by tests and local development;
// the MySQL implementation (migrations/) must satisfy the same contract.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

var (
	ErrNotFound   = errors.New("not found")
	ErrConflict   = errors.New("conflict")
	ErrTokenInval = errors.New("token invalid, expired or already used")
)

// EnrollToken is a one-time bootstrap token. Only its hash is stored.
type EnrollToken struct {
	Hash      string
	Hostname  string
	Env       api.Env
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    *time.Time
}

// JobFilter narrows ListJobs. Zero values mean "any".
type JobFilter struct {
	AgentID string
	State   api.JobState
	Limit   int
}

// JobUpdate is one state change reported for a job.
type JobUpdate struct {
	From    api.JobState // expected current state; the update fails with ErrConflict otherwise
	To      api.JobState
	Message string
	Result  json.RawMessage
	Time    time.Time
}

// AuditEntry records who did what (DESIGN 4, audit_log).
type AuditEntry struct {
	Time   time.Time
	Actor  string
	Action string
	Target string
	Env    api.Env
	Params json.RawMessage
}

// Store is everything the controller persists.
type Store interface {
	CreateEnrollToken(ctx context.Context, t EnrollToken) error
	// ConsumeEnrollToken marks the token used and returns it; it fails with ErrTokenInval
	// if the token is unknown, expired or already used.
	ConsumeEnrollToken(ctx context.Context, hash string, now time.Time) (EnrollToken, error)

	// UpsertAgent inserts the agent or replaces the one with the same ID.
	UpsertAgent(ctx context.Context, a api.Agent) error
	GetAgent(ctx context.Context, id string) (api.Agent, error)
	GetAgentByHostname(ctx context.Context, hostname string) (api.Agent, error)
	ListAgents(ctx context.Context) ([]api.Agent, error)
	TouchAgent(ctx context.Context, id string, hb api.HeartbeatRequest, now time.Time) error
	// SetPendingCert records a renewed certificate, provided cur is still the agent's current
	// serial (ErrConflict otherwise, e.g. the host was re-enrolled meanwhile). It replaces any
	// earlier pending one.
	SetPendingCert(ctx context.Context, id, cur, serial string, notAfter time.Time) error
	// PromoteCert makes the pending certificate current once the agent has used it.
	// ErrConflict if serial is not the pending one.
	PromoteCert(ctx context.Context, id, serial string) error

	CreateJob(ctx context.Context, j api.Job) error
	GetJob(ctx context.Context, id string) (api.Job, error)
	ListJobs(ctx context.Context, f JobFilter) ([]api.Job, error)
	// ClaimNextJob moves the oldest due PENDING job of the agent to ACCEPTED and returns it.
	// PENDING jobs whose not_after has passed are moved to EXPIRED on the way.
	// It returns (nil, nil) when nothing is due.
	ClaimNextJob(ctx context.Context, agentID string, now time.Time) (*api.Job, error)
	UpdateJob(ctx context.Context, id string, u JobUpdate) (api.Job, error)
	AppendJobEvent(ctx context.Context, id string, e api.JobEvent) error
	ListJobEvents(ctx context.Context, id string) ([]api.JobEvent, error)

	ListUserRoles(ctx context.Context, user string) ([]api.UserRole, error)
	SetUserRole(ctx context.Context, r api.UserRole) error

	AppendAudit(ctx context.Context, e AuditEntry) error
}
