// Package api holds the wire types shared by dba-agent, dba-controller and dbactl.
// Nothing in here may depend on agent- or controller-only code.
package api

import (
	"encoding/json"
	"time"
)

// Env is the environment an agent belongs to. Only three values are allowed (DESIGN 3.6).
type Env string

const (
	EnvProd Env = "prod"
	EnvStg  Env = "stg"
	EnvDev  Env = "dev"
)

// Valid reports whether e is one of the allowed environments.
func (e Env) Valid() bool {
	switch e {
	case EnvProd, EnvStg, EnvDev:
		return true
	}
	return false
}

// ErrorResponse is the body of every non-2xx response.
type ErrorResponse struct {
	Error string `json:"error"`
}

// ---------- agent → controller ----------

// EnrollRequest is sent once, with a bootstrap token, to obtain a client certificate.
type EnrollRequest struct {
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
	Env      Env    `json:"env"`
	CSRPEM   string `json:"csr_pem"`
}

// EnrollResponse carries the issued client certificate and the CA to pin.
type EnrollResponse struct {
	AgentID   string `json:"agent_id"`
	CertPEM   string `json:"cert_pem"`
	CACertPEM string `json:"ca_cert_pem"`
}

// HeartbeatRequest is sent periodically by the agent.
type HeartbeatRequest struct {
	AgentVersion string   `json:"agent_version"`
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	RunningJobs  []string `json:"running_jobs,omitempty"`
}

// HeartbeatResponse lets the agent detect clock skew.
type HeartbeatResponse struct {
	ServerTime time.Time `json:"server_time"`
}

// ---------- jobs ----------

// JobState is a state of the job state machine (DESIGN 5.2).
type JobState string

const (
	JobPending    JobState = "PENDING"
	JobAccepted   JobState = "ACCEPTED"
	JobPrecheck   JobState = "PRECHECK"
	JobRunning    JobState = "RUNNING"
	JobPostcheck  JobState = "POSTCHECK"
	JobSucceeded  JobState = "SUCCEEDED"
	JobFailed     JobState = "FAILED"
	JobRolledBack JobState = "ROLLED_BACK"
	JobExpired    JobState = "EXPIRED"
	JobCanceled   JobState = "CANCELED"
)

// Terminal reports whether no further transition is possible from s
// (FAILED may still move to ROLLED_BACK, but it is terminal for scheduling purposes).
func (s JobState) Terminal() bool {
	switch s {
	case JobSucceeded, JobFailed, JobRolledBack, JobExpired, JobCanceled:
		return true
	}
	return false
}

// transitions lists every allowed move of the job state machine.
var transitions = map[JobState][]JobState{
	JobPending:   {JobAccepted, JobCanceled, JobExpired},
	JobAccepted:  {JobPrecheck, JobFailed, JobCanceled},
	JobPrecheck:  {JobRunning, JobFailed},
	JobRunning:   {JobPostcheck, JobFailed},
	JobPostcheck: {JobSucceeded, JobFailed},
	JobFailed:    {JobRolledBack},
}

// CanTransition reports whether a job may move from one state to another.
func CanTransition(from, to JobState) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Job is one unit of work for one agent.
type Job struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	AgentID    string          `json:"agent_id"`
	Hostname   string          `json:"hostname"`
	Env        Env             `json:"env"`
	Params     json.RawMessage `json:"params,omitempty"`
	State      JobState        `json:"state"`
	Message    string          `json:"message,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
	NotBefore  *time.Time      `json:"not_before,omitempty"`
	NotAfter   *time.Time      `json:"not_after,omitempty"`
	StartedAt  *time.Time      `json:"started_at,omitempty"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
}

// JobEvent is reported by the agent for every state change or progress update.
type JobEvent struct {
	State    JobState        `json:"state"`
	Message  string          `json:"message,omitempty"`
	Progress float64         `json:"progress,omitempty"` // 0..1
	Result   json.RawMessage `json:"result,omitempty"`
	Time     time.Time       `json:"time"`
}

// JobDetail is a job with its event history.
type JobDetail struct {
	Job    Job        `json:"job"`
	Events []JobEvent `json:"events"`
}

// ---------- operator (dbactl) → controller ----------

// CreateTokenRequest asks for a one-time bootstrap token bound to one host and env.
type CreateTokenRequest struct {
	Hostname string        `json:"hostname"`
	Env      Env           `json:"env"`
	TTL      time.Duration `json:"ttl"`
}

// CreateTokenResponse returns the token once; only its hash is stored.
type CreateTokenResponse struct {
	Token         string    `json:"token"`
	ExpiresAt     time.Time `json:"expires_at"`
	CAFingerprint string    `json:"ca_fingerprint"` // sha256 of the CA certificate (DER), hex
	ControllerURL string    `json:"controller_url,omitempty"`
}

// Agent is the operator view of a registered agent.
type Agent struct {
	ID           string    `json:"id"`
	Hostname     string    `json:"hostname"`
	Env          Env       `json:"env"`
	OS           string    `json:"os,omitempty"`
	Arch         string    `json:"arch,omitempty"`
	AgentVersion string    `json:"agent_version,omitempty"`
	CertSerial   string    `json:"cert_serial"`
	CertNotAfter time.Time `json:"cert_not_after"`
	// PendingSerial is a renewed certificate the agent has not used yet. Until it does,
	// the current one stays valid, so a renewal lost in transit cannot lock the agent out.
	PendingSerial   string    `json:"pending_cert_serial,omitempty"`
	PendingNotAfter time.Time `json:"-"`
	EnrolledAt      time.Time `json:"enrolled_at"`
	LastSeen        time.Time `json:"last_seen,omitempty"`
}

// CreateJobRequest creates a job for one host.
type CreateJobRequest struct {
	Hostname  string          `json:"hostname"`
	Type      string          `json:"type"`
	Params    json.RawMessage `json:"params,omitempty"`
	NotBefore *time.Time      `json:"not_before,omitempty"`
	NotAfter  *time.Time      `json:"not_after,omitempty"`
	Confirm   string          `json:"confirm,omitempty"` // must equal Hostname for dangerous jobs (DESIGN 3.6)
}

// Role is an operator role, granted per environment.
type Role string

const (
	RoleViewer   Role = "viewer"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
)

// Rank orders roles so that a higher rank includes the lower ones.
func (r Role) Rank() int {
	switch r {
	case RoleViewer:
		return 1
	case RoleOperator:
		return 2
	case RoleAdmin:
		return 3
	}
	return 0
}

// UserRole grants a role to an OS user of the management server in one environment.
type UserRole struct {
	User string `json:"user"`
	Env  Env    `json:"env"`
	Role Role   `json:"role"`
}

// WhoAmI tells dbactl who the controller thinks the caller is.
type WhoAmI struct {
	User  string     `json:"user"`
	Roles []UserRole `json:"roles"`
}

// RenewCertRequest asks for a new client certificate for a fresh key.
type RenewCertRequest struct {
	CSRPEM string `json:"csr_pem"`
}

// RenewCertResponse carries the renewed certificate.
type RenewCertResponse struct {
	CertPEM   string    `json:"cert_pem"`
	CACertPEM string    `json:"ca_cert_pem"`
	NotAfter  time.Time `json:"not_after"`
}
