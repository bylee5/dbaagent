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

const expiredMsg = "not_after passed before the agent picked it up"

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
	RunID   string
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

// Fire is one firing of a schedule, applied atomically by FireSchedule.
type Fire struct {
	ScheduleID   string
	ExpectedNext time.Time  // the schedule's next_run_at as read; ErrConflict if it changed
	NewNext      *time.Time // nil: nothing further (a once schedule)
	Run          api.ScheduleRun
	Jobs         []api.Job
}

// SecretRecord is one sealed version of an escrowed secret. ListSecrets leaves
// WrappedDEK and Ciphertext empty.
type SecretRecord struct {
	AgentID    string
	Name       string
	Version    int
	KeyID      string
	WrappedDEK []byte
	Ciphertext []byte
	CreatedBy  string
	CreatedAt  time.Time
}

// SealFunc encrypts a secret value for the version about to be written.
type SealFunc func(version int) (keyID string, wrapped, ciphertext []byte, err error)

// AuditEntry records who did what (DESIGN 4, audit_log). ID is set when read back.
type AuditEntry struct {
	ID     int64
	Time   time.Time
	Actor  string
	Action string
	Target string
	Env    api.Env
	Params json.RawMessage
}

// Store is everything the controller persists.
type Store interface {
	// Health checks the connection and returns the schema version (the last applied migration;
	// "memory" for the in-memory store).
	Health(ctx context.Context) (string, error)

	CreateEnrollToken(ctx context.Context, t EnrollToken) error
	// ConsumeEnrollToken marks the token used and returns it; it fails with ErrTokenInval
	// if the token is unknown, expired or already used.
	ConsumeEnrollToken(ctx context.Context, hash string, now time.Time) (EnrollToken, error)

	// UpsertAgent inserts the agent or replaces the one with the same ID.
	UpsertAgent(ctx context.Context, a api.Agent) error
	GetAgent(ctx context.Context, id string) (api.Agent, error)
	GetAgentByHostname(ctx context.Context, hostname string) (api.Agent, error)
	ListAgents(ctx context.Context) ([]api.Agent, error)
	// TouchAgent records a heartbeat. If the agent was marked offline it is cleared and the
	// time it went offline is returned, so the caller can report the recovery once.
	TouchAgent(ctx context.Context, id string, hb api.HeartbeatRequest, now time.Time) (wasOffline *time.Time, err error)
	// MarkAgentOffline marks the agent offline at at, if it is not already and its last
	// heartbeat (or enrollment) is before cutoff. It reports whether this call marked it, so
	// with several controllers only one reports the transition.
	MarkAgentOffline(ctx context.Context, id string, cutoff, at time.Time) (bool, error)
	// SetInventory records the agent's inventory report.
	SetInventory(ctx context.Context, id string, inv api.Inventory, at time.Time) error
	// ExpireJobs moves every PENDING job whose not_after has passed to EXPIRED and returns them.
	ExpireJobs(ctx context.Context, now time.Time) ([]api.Job, error)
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
	// It returns (nil, nil) when nothing is due. A job of a schedule run is skipped while
	// max_parallel jobs of that run are active (ACCEPTED through POSTCHECK). A step of a
	// change is skipped until every earlier step of the change has SUCCEEDED.
	ClaimNextJob(ctx context.Context, agentID string, now time.Time) (*api.Job, error)
	UpdateJob(ctx context.Context, id string, u JobUpdate) (api.Job, error)
	AppendJobEvent(ctx context.Context, id string, e api.JobEvent) error
	ListJobEvents(ctx context.Context, id string) ([]api.JobEvent, error)

	ListUserRoles(ctx context.Context, user string) ([]api.UserRole, error)
	SetUserRole(ctx context.Context, r api.UserRole) error

	AppendAudit(ctx context.Context, e AuditEntry) error
	// ListAudit lists entries newest first (docs/webui.md 7).
	ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, error)

	WebStore
	ChangeStore
	ConfStore
	DiagStore
	MaskStore
	AlertStore
	LogStore
	LogExportStore

	CreateSchedule(ctx context.Context, sc api.Schedule) error // ErrConflict on a taken name
	// GetSchedule finds a schedule by ID or by name.
	GetSchedule(ctx context.Context, key string) (api.Schedule, error)
	ListSchedules(ctx context.Context) ([]api.Schedule, error)
	SetScheduleEnabled(ctx context.Context, id string, enabled bool, next *time.Time) error
	// DueSchedules lists enabled schedules whose next_run_at is at or before now.
	DueSchedules(ctx context.Context, now time.Time) ([]api.Schedule, error)
	// FireSchedule advances the schedule, records the run and creates its jobs in one
	// transaction. ErrConflict if another controller fired it first.
	FireSchedule(ctx context.Context, f Fire) error
	ListScheduleRuns(ctx context.Context, scheduleID string, limit int) ([]api.ScheduleRun, error)
	// HaltRun marks a started run with halt_on_failure as halted and cancels its PENDING jobs.
	// It returns how many jobs were canceled; (0, nil) if the run does not halt.
	HaltRun(ctx context.Context, runID, message string, at time.Time) (int, error)

	// PutSecret stores the next version (1, 2, ...) of agentID's secret name; seal is called
	// with that version and may be called again if the transaction is retried.
	PutSecret(ctx context.Context, agentID, name, createdBy string, at time.Time, seal SealFunc) (int, error)
	// GetSecret returns a version; version 0 means the latest.
	GetSecret(ctx context.Context, agentID, name string, version int) (SecretRecord, error)
	// ListSecrets lists every version, without sealed bytes; agentID "" lists all agents.
	ListSecrets(ctx context.Context, agentID string) ([]SecretRecord, error)
	// SecretKeyIDs lists the distinct master key IDs secrets are sealed with, web users' TOTP
	// secrets included.
	SecretKeyIDs(ctx context.Context) ([]string, error)
	// RewrapSecrets replaces the wrapped data key of every secret in one transaction
	// (master key rotation) and returns how many were rewrapped. Web users' TOTP secrets are
	// rewrapped too; they are passed as TOTPRecord gives them.
	RewrapSecrets(ctx context.Context, rewrap func(SecretRecord) (keyID string, wrapped []byte, err error)) (int, error)
	// PutGlobalSecret stores the next version of a controller secret (no agent: AgentID is
	// "" in its records); GetGlobalSecret returns a version, 0 for the latest. They are
	// counted by SecretKeyIDs and rewrapped by RewrapSecrets.
	PutGlobalSecret(ctx context.Context, name, createdBy string, at time.Time, seal SealFunc) (int, error)
	GetGlobalSecret(ctx context.Context, name string, version int) (SecretRecord, error)

	// ListCompat lists the backup tool compatibility rules (D15), ordered by package and series.
	ListCompat(ctx context.Context) ([]api.CompatRule, error)
	// PutCompat inserts or replaces the rule for (ServerPackage, Series).
	PutCompat(ctx context.Context, r api.CompatRule) error
	// DeleteCompat removes a rule; ErrNotFound if there is none.
	DeleteCompat(ctx context.Context, serverPackage, series string) error

	// PutBackup inserts or replaces the record with the same ID.
	PutBackup(ctx context.Context, b api.Backup) error
	GetBackup(ctx context.Context, id string) (api.Backup, error)
	// ListBackups lists records newest first (by manifest started_at).
	ListBackups(ctx context.Context, f BackupFilter) ([]api.Backup, error)
	// MarkBackupDeleted records that the backup's objects were removed, and by whom
	// (dba-controller for retention).
	MarkBackupDeleted(ctx context.Context, id string, at time.Time, by string) error
	// SetBackupVerified records a successful restore_test of the backup.
	SetBackupVerified(ctx context.Context, id string, at time.Time) error

	// PutBackupPolicy inserts or replaces the policy of (env, hostname, engine).
	PutBackupPolicy(ctx context.Context, p api.BackupPolicy) error
	GetBackupPolicy(ctx context.Context, env api.Env, hostname, engine string) (api.BackupPolicy, error)
	// ListBackupPolicies lists the stored policies of env ("" for all), env policies first.
	ListBackupPolicies(ctx context.Context, env api.Env) ([]api.BackupPolicy, error)
	DeleteBackupPolicy(ctx context.Context, env api.Env, hostname, engine string) error

	// Named S3 storages (docs/backup-redesign.md 8.2).
	PutStorage(ctx context.Context, st api.Storage) error
	GetStorage(ctx context.Context, name string) (api.Storage, error)
	ListStorages(ctx context.Context) ([]api.Storage, error)
	DeleteStorage(ctx context.Context, name string) error
	// PutStorageUsage replaces the rows of day.
	PutStorageUsage(ctx context.Context, day string, rows []api.StorageUsage) error
	// ListStorageUsage lists the rows from day since on, oldest first.
	ListStorageUsage(ctx context.Context, since string) ([]api.StorageUsage, error)
}

// AuditFilter narrows ListAudit. Zero values mean "any"; BeforeID pages backwards.
type AuditFilter struct {
	Actor    string
	Action   string
	Target   string
	Env      api.Env
	Since    time.Time
	Until    time.Time
	BeforeID int64
	Limit    int // default and maximum 500
}

// BackupFilter narrows ListBackups. Zero values mean "any".
type BackupFilter struct {
	Hostname string
	Env      api.Env
	Engine   string
	Status   string
	Kind     string // auto or manual
	Limit    int
}

// DefaultCompat is the rule migration 0006 seeds; the in-memory store starts with it too.
var DefaultCompat = api.CompatRule{
	ServerPackage: "mysql", Series: api.CompatAny, ToolRepo: "mysqlsh", ToolPackage: "mysql-shell",
	Note: "MySQL Shell >= server version", UpdatedBy: "migration",
}
