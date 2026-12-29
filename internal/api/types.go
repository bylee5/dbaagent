// Package api holds the wire types shared by dba-agent, dba-controller and dbactl.
// Nothing in here may depend on agent- or controller-only code.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	// Address is set by the controller from the connection (the IP Prometheus scrapes); an
	// agent cannot send it.
	Address string `json:"-"`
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
	// ScheduleID and RunID are set on jobs created by a schedule.
	ScheduleID string `json:"schedule_id,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	// ChangeID and Step are set on the jobs of a server change (docs/server-edit.md): step
	// N+1 starts only after step N succeeded.
	ChangeID string `json:"change_id,omitempty"`
	Step     int    `json:"step,omitempty"`
	// After is a job, maybe of another server, that must succeed first (a replica setup, docs/
	// ha.md 6): the job waits for it and is canceled when it ends otherwise.
	After string `json:"after,omitempty"`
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
	// OfflineSince is set when heartbeats stopped (controller offline_after).
	OfflineSince *time.Time `json:"offline_since,omitempty"`
	// Address is the IP the last heartbeat came from; http_sd targets use it.
	Address string `json:"address,omitempty"`
	// Inventory is the agent's last report (PUT /v1/agents/{id}/inventory).
	Inventory   *Inventory `json:"inventory,omitempty"`
	InventoryAt *time.Time `json:"inventory_at,omitempty"`
	// MaintWindow is the server's maintenance window ("03:00-06:00" daily, or on some
	// weekdays "sat 03:00-06:00", Asia/Seoul); empty means the controller default.
	MaintWindow string `json:"maint_window,omitempty"`
	// AutoUpgrade is the server's automatic minor upgrade: AutoUpgradeOn, AutoUpgradeOff, or
	// "" to follow its env (docs/server-maintenance.md 7).
	AutoUpgrade string `json:"auto_upgrade,omitempty"`
}

// Automatic minor upgrade modes of a server.
const (
	AutoUpgradeOn  = "on"
	AutoUpgradeOff = "off"
	AutoUpgradeEnv = "env" // in requests: follow the env (stored as "")
)

// AutoUpgradeRequest sets a server's automatic minor upgrade.
type AutoUpgradeRequest struct {
	Mode string `json:"mode"` // on, off, env
}

// EnvAutoUpgrade is an env's default for automatic minor upgrades.
type EnvAutoUpgrade struct {
	Env       Env       `json:"env"`
	Enabled   bool      `json:"enabled"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Recommendation is the version of a program's repository (one major) to upgrade to: the
// default in version lists and the target of automatic upgrades
// (docs/server-maintenance.md 6).
type Recommendation struct {
	Program string    `json:"program"` // mysql, node_exporter, dba-agent
	Repo    string    `json:"repo"`    // mysql84
	Version string    `json:"version"` // EVR
	SetBy   string    `json:"set_by"`
	SetAt   time.Time `json:"set_at"`
	// HaltedAt is set when an automatic upgrade to Version failed: automatic upgrades to it
	// stop everywhere until it is set again.
	HaltedAt   *time.Time `json:"halted_at,omitempty"`
	HaltReason string     `json:"halt_reason,omitempty"`
}

// VersionOption is one build in a version list (docs/server-maintenance.md 5).
type VersionOption struct {
	EVR         string `json:"evr"`
	Latest      bool   `json:"latest,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	Installed   bool   `json:"installed,omitempty"`
	// UsedBy counts the servers (that the caller can see) running this build, per env.
	UsedBy map[Env]int   `json:"used_by,omitempty"`
	Backup *BackupCompat `json:"backup,omitempty"` // engines that are backed up (D15)
}

// VersionList is the builds of one program's repository on a server, newest first, from
// the agent's inventory (GET /v1/agents/{host}/versions).
type VersionList struct {
	Program   string          `json:"program"`
	Repo      string          `json:"repo"`
	Installed string          `json:"installed,omitempty"`
	At        time.Time       `json:"at,omitzero"` // when the agent listed the repository
	Versions  []VersionOption `json:"versions"`
}

// Pending maintenance states (docs/server-maintenance.md 4).
const (
	PendingAvailable      = "available"       // a newer build to upgrade to
	PendingScheduled      = "scheduled"       // in a change that has not started
	PendingRunning        = "running"         // in a running change
	PendingAuto           = "auto"            // in a change the automatic upgrade made
	PendingNotRecommended = "not_recommended" // newer than the recommendation: not offered
)

// PendingItem is one row of a server's pending maintenance.
type PendingItem struct {
	Program   string `json:"program"`
	Kind      string `json:"kind"`
	Repo      string `json:"repo,omitempty"`
	Installed string `json:"installed"` // EVR
	// Target is the build to upgrade to: the recommendation, else the newest.
	Target      string     `json:"target,omitempty"`
	Latest      string     `json:"latest,omitempty"`
	Recommended bool       `json:"recommended,omitempty"`
	State       string     `json:"state"`
	ChangeID    string     `json:"change_id,omitempty"`
	NotBefore   *time.Time `json:"not_before,omitempty"`
}

// MaintenanceInfo is a server's maintenance card (GET /v1/agents/{host}/maintenance).
type MaintenanceInfo struct {
	Hostname  string    `json:"hostname"`
	Window    string    `json:"window"`    // "03:00-06:00", "sat 03:00-06:00"
	WindowKo  string    `json:"window_ko"` // "매일 03:00-06:00"
	WindowSet bool      `json:"window_set"`
	NextStart time.Time `json:"next_start"`
	NextEnd   time.Time `json:"next_end"`
	InWindow  bool      `json:"in_window"`
	// AutoUpgrade is the server's own setting ("" follows the env); EnvAutoUpgrade the env's
	// default; AutoEffective what applies.
	AutoUpgrade    string        `json:"auto_upgrade,omitempty"`
	EnvAutoUpgrade bool          `json:"env_auto_upgrade"`
	AutoEffective  bool          `json:"auto_effective"`
	Pending        []PendingItem `json:"pending"`
}

// RecommendRequest sets a recommendation. Repo may be left out when the version tells it.
type RecommendRequest struct {
	Program string `json:"program"`
	Repo    string `json:"repo,omitempty"`
	Version string `json:"version"`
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

// Schedule kinds and misfire policies (DESIGN 4, 5.2).
const (
	ScheduleCron = "cron"
	ScheduleOnce = "once"

	MisfireSkip    = "skip"     // a run missed by more than its window is recorded as skipped
	MisfireRunOnce = "run_once" // a missed run happens once, as soon as possible
)

// Run statuses.
const (
	RunStarted = "started" // jobs created
	RunSkipped = "skipped" // missed (misfire skip)
	RunDenied  = "denied"  // the schedule's creator no longer has the required role
	RunHalted  = "halted"  // a job failed; pending jobs were canceled
)

// Target selects the agents a schedule runs on. One env per schedule, so the env's
// policy (role, confirm) applies to the whole schedule.
type Target struct {
	Env   Env      `json:"env"`
	Hosts []string `json:"hosts,omitempty"` // empty: every agent in Env at fire time
}

// Schedule creates jobs on a cron schedule or once, on several hosts, max_parallel at a time.
type Schedule struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Kind          string          `json:"kind"`
	Cron          string          `json:"cron,omitempty"` // 5 fields, or 6 with seconds; @daily etc.
	RunAt         *time.Time      `json:"run_at,omitempty"`
	TZ            string          `json:"tz"`
	JobType       string          `json:"job_type"`
	Params        json.RawMessage `json:"params,omitempty"`
	Target        Target          `json:"target"`
	MaxParallel   int             `json:"max_parallel"`
	Window        time.Duration   `json:"window"` // jobs of a run must start within this
	HaltOnFailure bool            `json:"halt_on_failure"`
	Misfire       string          `json:"misfire"`
	Enabled       bool            `json:"enabled"`
	CreatedBy     string          `json:"created_by"`
	CreatedAt     time.Time       `json:"created_at"`
	NextRunAt     *time.Time      `json:"next_run_at,omitempty"`
	LastRunAt     *time.Time      `json:"last_run_at,omitempty"`
}

// ScheduleRun is one firing of a schedule.
type ScheduleRun struct {
	ID            string    `json:"id"`
	ScheduleID    string    `json:"schedule_id"`
	RunAt         time.Time `json:"run_at"` // the slot it was due for
	FiredAt       time.Time `json:"fired_at"`
	Status        string    `json:"status"`
	Message       string    `json:"message,omitempty"`
	MaxParallel   int       `json:"max_parallel"`
	HaltOnFailure bool      `json:"halt_on_failure"`
	Jobs          int       `json:"jobs"`
	// JobStates counts the run's jobs by state; filled by the API, not stored.
	JobStates map[JobState]int `json:"job_states,omitempty"`
}

// CreateScheduleRequest creates a schedule. Zero values take defaults: tz Asia/Seoul,
// max_parallel 1, window 4h, halt_on_failure true, misfire skip.
type CreateScheduleRequest struct {
	Name        string          `json:"name"`
	Cron        string          `json:"cron,omitempty"`
	RunAt       *time.Time      `json:"run_at,omitempty"` // exactly one of Cron and RunAt
	TZ          string          `json:"tz,omitempty"`
	JobType     string          `json:"job_type"`
	Params      json.RawMessage `json:"params,omitempty"`
	Target      Target          `json:"target"`
	MaxParallel int             `json:"max_parallel,omitempty"`
	Window      time.Duration   `json:"window,omitempty"`
	NoHalt      bool            `json:"no_halt,omitempty"`
	Misfire     string          `json:"misfire,omitempty"`
	Confirm     string          `json:"confirm,omitempty"` // must equal Name when the job type needs confirm in Target.Env
}

// ScheduleDetail is a schedule with its recent runs.
type ScheduleDetail struct {
	Schedule Schedule      `json:"schedule"`
	Runs     []ScheduleRun `json:"runs"`
}

// PutSecretRequest escrows a secret the agent generated (DESIGN 3.5.1: escrow before use).
type PutSecretRequest struct {
	Value string `json:"value"`
}

// SecretMeta describes a stored secret version; it never carries the value.
type SecretMeta struct {
	Hostname  string    `json:"hostname,omitempty"`
	Env       Env       `json:"env,omitempty"`
	Name      string    `json:"name"`
	Version   int       `json:"version"`
	KeyID     string    `json:"key_id,omitempty"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// SecretValue is a decrypted secret.
type SecretValue struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	Value   string `json:"value"`
}

// RekeyResponse reports a master key rotation.
type RekeyResponse struct {
	KeyID     string `json:"key_id"`
	Rewrapped int    `json:"rewrapped"`
}

// ExportKeysRequest asks for an encrypted backup of the controller's key files.
type ExportKeysRequest struct {
	Passphrase string `json:"passphrase"`
}

// VaultStatus is the controller vault's state (docs/credential-reset.md 4): never the key.
type VaultStatus struct {
	Sealed bool   `json:"sealed"`           // the key is not loaded: run dbactl vault unseal
	Mode   string `json:"mode"`             // file (opened by itself at start) | sealed (passphrase)
	KeyID  string `json:"key_id,omitempty"` // when unsealed
}

// VaultSealRequest turns sealed mode on, or off with Disable, or unseals with Passphrase.
type VaultSealRequest struct {
	Passphrase string `json:"passphrase,omitempty"`
	Disable    bool   `json:"disable,omitempty"`
}

// ExportKeysResponse carries the age-encrypted, armored backup.
type ExportKeysResponse struct {
	Backup string   `json:"backup"`
	Files  []string `json:"files"`
}

// CompatAny is the series of a rule that applies to every version of the server package.
const CompatAny = "*"

// CompatRule says which backup tool a server version needs (DESIGN 6.3, D15): a version
// without a usable tool in the repository is not installed.
type CompatRule struct {
	ServerPackage string `json:"server_package"` // mysql, mongodb
	// Series is a version prefix ("8.4", "9.0") or CompatAny. The longest match wins.
	Series      string `json:"series"`
	ToolRepo    string `json:"tool_repo"`    // mysqlsh, mongodb-tools100
	ToolPackage string `json:"tool_package"` // mysql-shell, mongodb-tools
	// MinToolVersion is the oldest usable tool version; "" means the server's own x.y.z.
	MinToolVersion string    `json:"min_tool_version,omitempty"`
	Note           string    `json:"note,omitempty"`
	UpdatedBy      string    `json:"updated_by,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
}

// PkgVersionsParams are the params of a pkg_versions job.
type PkgVersionsParams struct {
	Repo string `json:"repo,omitempty"`
	Name string `json:"name,omitempty"` // default: the repository's main package
	// Repos lists several repositories' main packages in one job (the server edit screen);
	// the result then has one entry per repository in Results.
	Repos []string `json:"repos,omitempty"`
}

// BackupCompat tells whether a server build has a usable backup tool (D15).
type BackupCompat struct {
	OK     bool   `json:"ok"`
	Tool   string `json:"tool,omitempty"`   // newest usable tool build
	Need   string `json:"need,omitempty"`   // e.g. "mysql-shell >= 8.4.13 from mysqlsh"
	Reason string `json:"reason,omitempty"` // why it is blocked
}

// PkgVersion is one available build.
type PkgVersion struct {
	EVR    string        `json:"evr"`
	Arch   string        `json:"arch,omitempty"`
	Backup *BackupCompat `json:"backup,omitempty"` // only for packages that are backed up
}

// PkgVersionsResult is the result of a pkg_versions job.
type PkgVersionsResult struct {
	Repo      string       `json:"repo"`
	Name      string       `json:"name"`
	Installed string       `json:"installed,omitempty"` // EVR
	Versions  []PkgVersion `json:"versions"`
	// Error is why a repository of a Repos query could not be listed.
	Error   string              `json:"error,omitempty"`
	Results []PkgVersionsResult `json:"results,omitempty"`
}

// Inventory is what an agent reports about its host when it changes (DESIGN 3.2).
type Inventory struct {
	OSRelease string `json:"os_release,omitempty"` // PRETTY_NAME of /etc/os-release
	Kernel    string `json:"kernel,omitempty"`
	// MetricsPort is the port of the agent's /metrics; 0 when disabled.
	MetricsPort int                `json:"metrics_port,omitempty"`
	Packages    []InstalledPackage `json:"packages,omitempty"`
	Exporters   []ExporterStatus   `json:"exporters,omitempty"`
	// Instances are the database servers on the host: one per engine, MySQL and MongoDB may
	// run side by side.
	Instances []Instance `json:"instances,omitempty"`
	// Available are the tools and exporters for this host's engines that are not installed
	// but are in their repositories, with the newest build there.
	Available []AvailablePackage `json:"available,omitempty"`
	// OldDirs are the data directories restores moved aside (*.before-restore-*), to delete
	// with restore_cleanup when no longer needed (docs/backup-redesign.md 10).
	OldDirs []OldDir `json:"old_dirs,omitempty"`
	// ConfFiles are the files the agent can file-back up (docs/conf-backup-redesign.md 5.5): the
	// managed engines' and the installed packages' catalog files and the policy's extra paths,
	// whatever the policy turns off.
	ConfFiles []ConfTarget `json:"conf_files,omitempty"`
	// JobKey is the agent's age recipient for secrets handed to one job (mssql_adopt's admin
	// login, docs/windows-mssql.md 5.1).
	JobKey string `json:"job_key,omitempty"`
	// RebootPending is set when Windows waits for a restart to finish an update, with the
	// registry keys that say so (docs/mssql-patch.md 4.1).
	RebootPending bool     `json:"reboot_pending,omitempty"`
	RebootReasons []string `json:"reboot_reasons,omitempty"`
}

// ConfTarget is a file an agent can file-back up.
type ConfTarget struct {
	Package string `json:"package"`
	Path    string `json:"path"`
	Engine  string `json:"engine,omitempty"`
	Format  string `json:"format"`
	Missing bool   `json:"missing,omitempty"` // not on the disk now
}

// OldDir is a directory a restore moved aside.
type OldDir struct {
	Engine  string    `json:"engine"`
	Path    string    `json:"path"`
	Bytes   int64     `json:"bytes"`
	MovedAt time.Time `json:"moved_at"` // from its name
}

// RestoreCleanupParams are the params of a restore_cleanup job.
type RestoreCleanupParams struct {
	Paths []string `json:"paths"`
}

// RestoreCleanupResult is the result of a restore_cleanup job.
type RestoreCleanupResult struct {
	Deleted []string `json:"deleted"`
	Bytes   int64    `json:"bytes"`
}

// RestorePlanRequest asks the controller to check a restore before it is created
// (POST /v1/restores/plan, docs/backup-redesign.md 10).
type RestorePlanRequest struct {
	Hostname string        `json:"hostname"` // the target
	Restore  RestoreParams `json:"restore"`
	// Test plans a restore_test (into a scratch server on the target) instead.
	Test bool `json:"test,omitempty"`
}

// RestoreCheck is one check of a restore plan.
type RestoreCheck struct {
	Name    string `json:"name"`
	Level   string `json:"level"` // ok, warn or error
	Message string `json:"message"`
}

// RestorePlan is the controller's view of a restore: what it reads, what it needs, what may fail.
type RestorePlan struct {
	OK       bool           `json:"ok"` // no check is an error
	Checks   []RestoreCheck `json:"checks"`
	Backup   *Backup        `json:"backup,omitempty"`
	Chain    []string       `json:"chain,omitempty"` // physical: full first
	Copy     string         `json:"copy,omitempty"`  // the copy read: s3:default, local:/backup
	Bytes    int64          `json:"bytes"`           // to read
	Role     Role           `json:"role,omitempty"`  // needed to create it
	Confirm  bool           `json:"confirm"`         // the hostname must be typed
	JobType  string         `json:"job_type"`
	Params   *RestoreParams `json:"params,omitempty"` // as the job will get them
	Coverage []PITRRange    `json:"coverage,omitempty"`
}

// AvailablePackage is a package that could be installed: the newest build in its repository.
type AvailablePackage struct {
	Name   string `json:"name"`   // node-exporter
	Repo   string `json:"repo"`   // node-exporter1
	Latest string `json:"latest"` // EVR
	// Versions are every build in Repo, oldest first, as of VersionsAt
	// (docs/server-maintenance.md 5).
	Versions   []string  `json:"versions,omitempty"`
	VersionsAt time.Time `json:"versions_at,omitzero"`
}

// Instance is a database server the agent found on its host (DESIGN 4: instances).
type Instance struct {
	Engine  string `json:"engine"`            // mysql
	Version string `json:"version,omitempty"` // EVR of the server package
	Port    int    `json:"port,omitempty"`
	Datadir string `json:"datadir,omitempty"`
	Active  bool   `json:"active"`  // the service is running
	Managed bool   `json:"managed"` // the agent's account file exists: installed or adopted by the agent
	// Binlog is on (MySQL): PITR is possible.
	Binlog bool `json:"binlog,omitempty"`
	// Stopped is set while a service job has stopped it on purpose (docs/server-edit.md 4.4).
	Stopped bool `json:"stopped,omitempty"`
	// Name is the SQL Server instance (MSSQLSERVER for the default instance, SQLEXPRESS).
	Name string `json:"name,omitempty"`
	// Edition is the SQL Server edition (Standard Edition, Express Edition).
	Edition string `json:"edition,omitempty"`
	// Databases are the SQL Server databases, read while the agent can connect.
	Databases []InstanceDB `json:"databases,omitempty"`
	// Replication is read while the agent can connect (MySQL, MongoDB; docs/ha.md 3).
	Replication *Replication `json:"replication,omitempty"`
	// SQL Server's patch level (docs/mssql-patch.md 4.1): Build is ProductVersion
	// (16.0.4175.1), UpdateLevel ProductUpdateLevel (CU19), UpdateRef ProductUpdateReference
	// (KB number), Branch GDR or CU. Patches are the patches in the repository that fit Build,
	// newest first, as of PatchesAt.
	Build       string       `json:"build,omitempty"`
	UpdateLevel string       `json:"update_level,omitempty"`
	UpdateRef   string       `json:"update_ref,omitempty"`
	Branch      string       `json:"branch,omitempty"`
	Patches     []MSSQLPatch `json:"patches,omitempty"`
	PatchesAt   time.Time    `json:"patches_at,omitzero"`
}

// InstanceDB is one database of an instance (SQL Server).
type InstanceDB struct {
	Name     string `json:"name"`
	Recovery string `json:"recovery"` // FULL | SIMPLE | BULK_LOGGED
	State    string `json:"state"`    // ONLINE, RESTORING, …
	SizeMB   int64  `json:"size_mb"`
}

// InstalledPackage is one tracked package (catalog.TrackedPackages) installed on the host.
type InstalledPackage struct {
	Name string `json:"name"`
	EVR  string `json:"evr"`
	Arch string `json:"arch,omitempty"`
	// Latest is the newest build in the package's repository (the installed major's for the
	// engines), looked up every 6 hours; empty when not looked up (docs/webui.md 6.1).
	Latest string `json:"latest,omitempty"`
	// Versions are every build in that repository, oldest first, as of VersionsAt
	// (docs/server-maintenance.md 5).
	Versions   []string  `json:"versions,omitempty"`
	VersionsAt time.Time `json:"versions_at,omitzero"`
}

// ExporterStatus is a Prometheus exporter on the host (DESIGN 9.2).
type ExporterStatus struct {
	Name    string `json:"name"` // node_exporter
	Port    int    `json:"port"`
	EVR     string `json:"evr,omitempty"`
	Active  bool   `json:"active"`
	Enabled bool   `json:"enabled"`
	// Stopped is set while a service job has stopped it on purpose (docs/server-edit.md 4.4).
	Stopped bool `json:"stopped,omitempty"`
}

// ExporterParams are the params of exporter_install and exporter_update jobs.
type ExporterParams struct {
	Exporter       string `json:"exporter"`          // node_exporter
	Version        string `json:"version,omitempty"` // default: the latest in the repository
	Repo           string `json:"repo,omitempty"`    // default: the exporter's repository
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// ToolUpdateParams are the params of a tool_update job: the command-line tools the agent
// installs with an engine (mysql-shell; mongodb-tools, mongosh). An empty Tool updates every
// one installed on the host to the newest build of its repository.
type ToolUpdateParams struct {
	Tool           string `json:"tool,omitempty"`    // package name: mysql-shell, mongodb-tools, mongosh
	Version        string `json:"version,omitempty"` // only with Tool; default: the newest
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// ToolChange is one tool of a tool_update result.
type ToolChange struct {
	Tool    string `json:"tool"`
	Repo    string `json:"repo"`
	From    string `json:"from"`
	To      string `json:"to"`
	Changed bool   `json:"changed"`
	// Reported is the first line the tool prints for --version after the change.
	Reported string `json:"reported,omitempty"`
}

// ToolUpdateResult is the result of a tool_update job.
type ToolUpdateResult struct {
	Tools []ToolChange `json:"tools"`
}

// ExporterResult is the result of exporter_install and exporter_update jobs.
type ExporterResult struct {
	Exporter string `json:"exporter"`
	From     string `json:"from,omitempty"`
	To       string `json:"to"`
	Changed  bool   `json:"changed"`
	Port     int    `json:"port"`
	// Config is what happened to a monitoring agent's configuration file: written, or kept
	// when one was there (datadog-agent, docs/package-view.md 2.2).
	Config string `json:"config,omitempty"`
}

// DatadogConfig is what the agent writes to datadog.yaml. The controller hands it out only
// to the agent running a datadog-agent install or update job (docs/package-view.md 2.2).
type DatadogConfig struct {
	APIKey   string   `json:"api_key"`
	Site     string   `json:"site"`
	Hostname string   `json:"hostname"`
	Tags     []string `json:"tags"`
}

// DatadogStatus is GET /v1/datadog: whether the API key is set, never the key.
type DatadogStatus struct {
	KeySet  bool       `json:"key_set"`
	Version int        `json:"version,omitempty"`
	SetBy   string     `json:"set_by,omitempty"`
	SetAt   *time.Time `json:"set_at,omitempty"`
	Site    string     `json:"site"`
}

// Engines the agent installs and backs up.
const (
	EngineMySQL   = "mysql"
	EngineMongoDB = "mongodb"
	// EngineMSSQL (logremote.go) is SQL Server: on Windows hosts since docs/windows-mssql.md.
)

// BackupEngine reports whether the agent backs up engine: MySQL, MongoDB, SQL Server and PostgreSQL.
func BackupEngine(engine string) bool {
	return engine == EngineMySQL || engine == EngineMongoDB || engine == EngineMSSQL || engine == EnginePostgreSQL
}

// MSSQLAdoptParams are the params of mssql_adopt (docs/windows-mssql.md 5.1).
type MSSQLAdoptParams struct {
	Engine string `json:"engine"` // mssql
	// Instance names the instance when the host has more than one (MSSQLSERVER, SQLEXPRESS).
	Instance string `json:"instance,omitempty"`
	// Admin is MSSQLAdminLogin as JSON, sealed with jobkey.Seal to the agent's
	// Inventory.JobKey by dbactl: the controller never sees the password.
	Admin string `json:"admin"`
}

// MSSQLAdminLogin is the administrator login mssql_adopt uses once to create dba_agent.
type MSSQLAdminLogin struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// MSSQLAdoptResult is the result of mssql_adopt.
type MSSQLAdoptResult struct {
	Instance      string `json:"instance"`
	Version       string `json:"version"`
	Edition       string `json:"edition"`
	Login         string `json:"login"`          // dba_agent
	SecretVersion int    `json:"secret_version"` // the escrowed password's version
	Created       bool   `json:"created"`        // false: an existing login got a new password
}

// InstallParams are the params of install jobs (DESIGN 7.2, 7.6).
type InstallParams struct {
	Engine  string `json:"engine"`            // mysql
	Repo    string `json:"repo"`              // mysql84
	Version string `json:"version,omitempty"` // default: the latest in the repository
	// Settings are [mysqld] options written to my.cnf before the first start, for the values
	// that cannot change after initialization (lower_case_table_names, innodb_page_size) and
	// any other server option. MongoDB: dotted mongod.conf keys (net.bindIp,
	// replication.oplogSizeMB, storage.wiredTiger.engineConfig.cacheSizeGB).
	Settings map[string]string `json:"settings,omitempty"`
	// NoBinlog leaves the binary log off: no PITR (dev only, by choice).
	NoBinlog bool `json:"no_binlog,omitempty"`
}

// InstallResult is the result of an install job.
type InstallResult struct {
	Engine   string `json:"engine"`
	Version  string `json:"version"`            // EVR of the server package
	Tool     string `json:"tool,omitempty"`     // backup tool EVR (mysql-shell)
	Exporter string `json:"exporter,omitempty"` // exporter EVR
	Binlog   bool   `json:"binlog"`
	// Member is the replica set member's host:port (MongoDB).
	Member string `json:"member,omitempty"`
	// Secrets escrowed on the controller, name@version.
	Secrets []string `json:"secrets,omitempty"`
}

// UpdateParams are the params of update jobs: a version of the same major (DESIGN 7.3).
type UpdateParams struct {
	Engine         string `json:"engine"`
	Version        string `json:"version,omitempty"` // default: the latest in the installed repository
	Repo           string `json:"repo,omitempty"`    // default: the repository of the installed major
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// UpdateResult is the result of an update job.
type UpdateResult struct {
	Engine  string `json:"engine"`
	From    string `json:"from"`
	To      string `json:"to"`
	Changed bool   `json:"changed"`
	Tool    string `json:"tool,omitempty"` // mysql-shell EVR after the update
}

// MajorParams are the params of upgrade_check and major_upgrade (docs/major-upgrade.md 3):
// a program (engine, tool or exporter) moved to the repository of another major.
type MajorParams struct {
	Program string `json:"program"`           // mysql, mongodb, a tool package or an exporter name
	Repo    string `json:"repo"`              // the target repository: mysql97, mongosh3
	Version string `json:"version,omitempty"` // default: the latest in Repo
}

// Upgrade finding levels.
const (
	FindingBlock = "block" // the upgrade cannot go on
	FindingWarn  = "warn"  // it can, but read this
	FindingOK    = "ok"
)

// UpgradeFinding is one item of a major upgrade check.
type UpgradeFinding struct {
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// MajorResult is the result of upgrade_check and major_upgrade.
type MajorResult struct {
	Program  string           `json:"program"`
	Package  string           `json:"package,omitempty"`
	From     string           `json:"from,omitempty"` // installed EVR
	To       string           `json:"to,omitempty"`   // target EVR
	FromRepo string           `json:"from_repo,omitempty"`
	ToRepo   string           `json:"to_repo,omitempty"`
	OK       bool             `json:"ok"` // no block finding
	Findings []UpgradeFinding `json:"findings,omitempty"`
	Changed  bool             `json:"changed,omitempty"` // major_upgrade moved the program
	// Restore says the upgrade failed after the new server changed the data: only a restore
	// from a backup brings the old major back.
	Restore bool `json:"restore,omitempty"`
}

// FCVParams are the params of mongodb_fcv: raise featureCompatibilityVersion after a major
// upgrade (docs/major-upgrade.md 5.2).
type FCVParams struct {
	Version string `json:"version"` // 9.0
}

// FCVResult is the result of mongodb_fcv.
type FCVResult struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// BackupPosition is where a full backup stands in the server's change stream: PITR replays
// binary logs from here (DESIGN 7.4).
type BackupPosition struct {
	GTIDExecuted string `json:"gtid_executed,omitempty"`
	BinlogFile   string `json:"binlog_file,omitempty"`
	BinlogPos    int64  `json:"binlog_pos,omitempty"`
	ServerUUID   string `json:"server_uuid,omitempty"` // binlog/<server_uuid>/ in the bucket
	// MongoDB: the last oplog entry before the dump started ("t.i") and the replica set whose
	// oplog chunks continue from it (oplog/<replica_set_id>/ in the bucket).
	OplogTS      string `json:"oplog_ts,omitempty"`
	ReplicaSetID string `json:"replica_set_id,omitempty"`
	// PostgreSQL (docs/postgresql.md 7.1): the cluster's system identifier (wal/<system_id>/ in
	// the bucket), the WAL file holding the backup's start and its LSN.
	SystemID string `json:"system_id,omitempty"`
	WALFile  string `json:"wal_file,omitempty"`
	WALLSN   string `json:"wal_lsn,omitempty"`
}

// ManifestPart is one object of a backup the agent uploaded itself (MongoDB archive parts).
type ManifestPart struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest describes a finished full backup. It is uploaded last, as manifest.json next to
// the data: a backup without it is incomplete (DESIGN 8).
type Manifest struct {
	BackupID      string `json:"backup_id"`
	Env           Env    `json:"env"`
	Hostname      string `json:"hostname"`
	Engine        string `json:"engine"`
	EngineVersion string `json:"engine_version"` // EVR of the server package
	ServerVersion string `json:"server_version"` // SELECT VERSION()
	Tool          string `json:"tool"`           // mysqlsh
	ToolVersion   string `json:"tool_version"`
	// Kind is auto (the host's schedule) or manual (a backup job); Method logical or physical;
	// Level full or incremental (docs/backup-redesign.md 3-5). Empty in older manifests: auto,
	// logical, full.
	Kind       string         `json:"kind,omitempty"`
	Method     string         `json:"method,omitempty"`
	Level      string         `json:"level,omitempty"`
	Note       string         `json:"note,omitempty"` // why a manual backup was taken
	StartedAt  time.Time      `json:"started_at"`
	FinishedAt time.Time      `json:"finished_at"`
	Bucket     string         `json:"bucket"`
	Prefix     string         `json:"prefix"` // backups/<env>/<host>/<engine>/full/<id>/
	Position   BackupPosition `json:"position"`
	Consistent bool           `json:"consistent"`
	// ReplicaOf is the source (host:port) when the backup was taken on a MySQL replica
	// (docs/ha.md 7.4); Position is then the replica's own.
	ReplicaOf   string `json:"replica_of,omitempty"`
	Compression string `json:"compression"`
	Checksum    bool   `json:"checksum"`
	DataBytes   int64  `json:"data_bytes"`   // uncompressed table data
	StoredBytes int64  `json:"stored_bytes"` // objects in the bucket
	Objects     int    `json:"objects"`
	// Parts are the archive parts in order (MongoDB): restore concatenates them.
	Parts []ManifestPart `json:"parts,omitempty"`
	// Config is the engine configuration file when the backup was taken (DESIGN 8.2): the sha256
	// of its masked copy and the history key of that copy. Empty when not watched.
	ConfigSHA256 string `json:"config_sha256,omitempty"`
	ConfigKey    string `json:"config_key,omitempty"`
	// ConfSet is every conf file of the engine and its exporter when the backup was taken
	// (docs/conf-backup-redesign.md 4.3): retention keeps these copies while the backup lives.
	ConfSet []ConfRef `json:"conf_set,omitempty"`
	// Copies are where the backup is kept (docs/backup-redesign.md 8): the same objects under
	// Prefix in each. Empty in older manifests: one copy in Bucket.
	Copies []ManifestCopy `json:"copies,omitempty"`
	// ParentID is the backup an incremental one applies on (physical); FromLSN/ToLSN the InnoDB
	// log range it covers (docs/backup-redesign.md 5).
	ParentID string `json:"parent_id,omitempty"`
	FromLSN  string `json:"from_lsn,omitempty"`
	ToLSN    string `json:"to_lsn,omitempty"`
	// Databases are the SQL Server databases in the backup, one BACKUP DATABASE each, with the
	// LSNs restores and the log chain check need (docs/windows-mssql.md 5.2).
	Databases []ManifestDB `json:"databases,omitempty"`
}

// ManifestDB is one SQL Server database of a backup.
type ManifestDB struct {
	Name              string         `json:"name"`
	Recovery          string         `json:"recovery"` // FULL | SIMPLE | BULK_LOGGED
	Parts             []ManifestPart `json:"parts"`    // the .bak file, split
	FirstLSN          string         `json:"first_lsn"`
	LastLSN           string         `json:"last_lsn"`
	CheckpointLSN     string         `json:"checkpoint_lsn"`
	DatabaseBackupLSN string         `json:"database_backup_lsn"`
	Size              int64          `json:"size"` // backup_size: data before compression
	CopyOnly          bool           `json:"copy_only,omitempty"`
	// Files are the logical files with their physical names: a restore moves them.
	Files []MSSQLFile `json:"files,omitempty"`
}

// MSSQLFile is a database file (sys.master_files).
type MSSQLFile struct {
	Logical  string `json:"logical"`
	Physical string `json:"physical"`
	Type     string `json:"type"` // ROWS | LOG
}

// Backup locations (docs/backup-redesign.md 8).
const (
	LocationS3    = "s3"    // the agent's bucket or a named storage
	LocationLocal = "local" // a directory on the server itself
	LocationBoth  = "both"  // local first, then copied to S3
)

// DefaultLocalPath is where local backups go unless a server's settings say otherwise.
const DefaultLocalPath = "/backup"

// ManifestCopy is one place a backup is kept.
type ManifestCopy struct {
	Location string `json:"location"`          // s3 or local
	Storage  string `json:"storage,omitempty"` // named storage; "" the agent's bucket (s3)
	Bucket   string `json:"bucket,omitempty"`  // s3
	Path     string `json:"path,omitempty"`    // local: the directory the keys are under
	// DeletedAt is set when this copy was deleted (by DeletedBy) and the others are kept.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	DeletedBy string     `json:"deleted_by,omitempty"`
}

// Name is how the copy is shown: local:/backup, s3:default, s3:archive.
func (c ManifestCopy) Name() string {
	if c.Location == LocationLocal {
		return "local:" + c.Path
	}
	if c.Storage == "" {
		return "s3:default"
	}
	return "s3:" + c.Storage
}

// CopiesOf is the manifest's copies; an older manifest has one, in its bucket.
func (m Manifest) CopiesOf() []ManifestCopy {
	if len(m.Copies) == 0 {
		// written before copies existed: the agent's bucket (Bucket may be empty in a failed one)
		return []ManifestCopy{{Location: LocationS3, Bucket: m.Bucket}}
	}
	return m.Copies
}

// LiveCopies are the copies not deleted.
func (m Manifest) LiveCopies() []ManifestCopy {
	var out []ManifestCopy
	for _, c := range m.CopiesOf() {
		if c.DeletedAt == nil {
			out = append(out, c)
		}
	}
	return out
}

// HasLive reports whether a copy at location (s3 or local) is kept.
func (m Manifest) HasLive(location string) bool {
	for _, c := range m.LiveCopies() {
		if c.Location == location {
			return true
		}
	}
	return false
}

// LocationOf summarizes the live copies: s3, local, both or "" (none).
func (m Manifest) LocationOf() string {
	s3, local := m.HasLive(LocationS3), m.HasLive(LocationLocal)
	switch {
	case s3 && local:
		return LocationBoth
	case s3:
		return LocationS3
	case local:
		return LocationLocal
	}
	return ""
}

// Storage is a named S3 location for backups (docs/backup-redesign.md 8.2). The agents reach it
// with their own credentials (instance role); "default" is the bucket of agent.yaml.
type Storage struct {
	Name      string    `json:"name"`
	Bucket    string    `json:"bucket"`
	Region    string    `json:"region"`
	Endpoint  string    `json:"endpoint,omitempty"`
	Prefix    string    `json:"prefix,omitempty"` // ends in /
	SSE       string    `json:"sse,omitempty"`    // AES256 or aws:kms
	KMSKey    string    `json:"kms_key,omitempty"`
	Note      string    `json:"note,omitempty"`
	Builtin   bool      `json:"builtin,omitempty"` // the default bucket (controller.yaml)
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// StorageUsage is what one copy location held for one server and engine on a day (the
// storage page's trend). Target is s3:<storage> or local:<dir>.
type StorageUsage struct {
	Day      string `json:"day"` // 2006-01-02
	Target   string `json:"target"`
	Hostname string `json:"hostname"`
	Engine   string `json:"engine"`
	Env      Env    `json:"env"`
	Backups  int    `json:"backups"`
	Bytes    int64  `json:"bytes"`
}

// DefaultStorage is the name of the agents' own bucket.
const DefaultStorage = "default"

// StorageCheckResult is the result of a storage_check job.
type StorageCheckResult struct {
	Target    string `json:"target"` // s3://bucket/prefix or the local directory
	Writable  bool   `json:"writable"`
	Readable  bool   `json:"readable"`
	FreeBytes int64  `json:"free_bytes,omitempty"` // local
	Millis    int64  `json:"millis"`
}

// StorageCheckParams are the params of a storage_check job.
type StorageCheckParams struct {
	Location  string   `json:"location"` // s3 or local
	Storage   string   `json:"storage,omitempty"`
	Resolved  *Storage `json:"resolved,omitempty"` // filled in by the controller
	LocalPath string   `json:"local_path,omitempty"`
}

// BackupCopyParams are the params of a backup_copy job: copy a local backup to S3.
type BackupCopyParams struct {
	BackupID string   `json:"backup_id"`
	Engine   string   `json:"engine,omitempty"`   // filled in by the controller
	Path     string   `json:"path,omitempty"`     // the local copy's directory (controller)
	Storage  string   `json:"storage,omitempty"`  // "" the agent's bucket
	Resolved *Storage `json:"resolved,omitempty"` // filled in by the controller
}

// BackupCopyResult is the result of a backup_copy job.
type BackupCopyResult struct {
	BackupID string `json:"backup_id"`
	Target   string `json:"target"` // s3://bucket/prefix
	Bytes    int64  `json:"bytes"`
}

// BackupRef names a backup's local copy for backup_delete.
type BackupRef struct {
	ID     string `json:"id"`
	Engine string `json:"engine"`
	Path   string `json:"path"` // the local directory
}

// BackupDeleteParams are the params of a backup_delete job: delete the local copy of backups
// (the controller deletes S3 copies itself, D9).
type BackupDeleteParams struct {
	Backups []BackupRef `json:"backups"`
	By      string      `json:"by"` // who asked; recorded as the copy's deleted_by
}

// BackupDeleteResult is the result of a backup_delete job.
type BackupDeleteResult struct {
	Deleted []string `json:"deleted"`
	Missing []string `json:"missing,omitempty"` // no local copy found
	Bytes   int64    `json:"bytes"`
}

// Backup states.
const (
	BackupOK      = "ok"
	BackupFailed  = "failed"
	BackupDeleted = "deleted"
)

// Backup kinds, methods and levels (docs/backup-redesign.md 3-5).
const (
	BackupAuto       = "auto"   // taken on the host's schedule; retention deletes it
	BackupManual     = "manual" // taken by a job; kept until someone deletes it
	MethodLogical    = "logical"
	MethodPhysical   = "physical"
	MethodNative     = "native" // SQL Server BACKUP DATABASE (D21)
	LevelFull        = "full"
	LevelIncremental = "incremental"
)

// KindOf is the manifest's kind, auto for manifests written before kinds existed.
func (m Manifest) KindOf() string {
	if m.Kind == "" {
		return BackupAuto
	}
	return m.Kind
}

// MethodOf is the manifest's method, logical for manifests written before methods existed.
func (m Manifest) MethodOf() string {
	if m.Method == "" {
		return MethodLogical
	}
	return m.Method
}

// LevelOf is the manifest's level, full for manifests written before levels existed.
func (m Manifest) LevelOf() string {
	if m.Level == "" {
		return LevelFull
	}
	return m.Level
}

// Backup is the controller's record of a backup attempt (DESIGN 4: backups).
type Backup struct {
	ID         string     `json:"id"` // backup_id
	AgentID    string     `json:"agent_id"`
	Status     string     `json:"status"`
	Message    string     `json:"message,omitempty"`    // why it failed
	JobID      string     `json:"job_id,omitempty"`     // empty when the agent's own schedule ran it
	Kind       string     `json:"kind,omitempty"`       // auto or manual (the manifest's, set by the controller)
	CreatedBy  string     `json:"created_by,omitempty"` // who ran the job of a manual backup
	DeletedBy  string     `json:"deleted_by,omitempty"` // who deleted it; dba-controller for retention
	Manifest   Manifest   `json:"manifest"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"` // last successful restore_test
	DeletedAt  *time.Time `json:"deleted_at,omitempty"`
	RecordedAt time.Time  `json:"recorded_at"`
}

// BackupParams are the params of backup jobs.
type BackupParams struct {
	Engine  string `json:"engine"`
	Threads int    `json:"threads,omitempty"` // default 4
	// Inconsistent dumps without the global read lock: no PITR, tables at different points in
	// time. Refused in prod (DESIGN 7.4).
	Inconsistent bool `json:"inconsistent,omitempty"`
	// Kind is manual for a job (the default) and auto for the agent's own schedule.
	Kind   string `json:"kind,omitempty"`
	Method string `json:"method,omitempty"` // logical (default) or physical
	Note   string `json:"note,omitempty"`   // required for a manual backup
	// Level is full (default) or incremental (physical; the agent falls back to full when it
	// has no parent).
	Level string `json:"level,omitempty"`
	// Location is s3 (default), local or both; Storage names the S3 storage ("" the agent's
	// bucket), Resolved is that storage (filled in by the controller); LocalPath is the local
	// directory (default /backup) and LocalKeep how many full backups (with their
	// incrementals) stay there. LocalMaxGB caps the engine's automatic backups there (0 none):
	// past it the oldest go, never the newest full one with its incrementals.
	Location   string   `json:"location,omitempty"`
	Storage    string   `json:"storage,omitempty"`
	Resolved   *Storage `json:"resolved,omitempty"`
	LocalPath  string   `json:"local_path,omitempty"`
	LocalKeep  int      `json:"local_keep,omitempty"`
	LocalMaxGB int      `json:"local_max_gb,omitempty"`
	// IncrMax ends a chain: after this many incrementals the next backup is full (default 13).
	IncrMax int `json:"incr_max,omitempty"`
	// Databases limits a manual SQL Server backup to these databases (mssql_patch
	// backup_before=system, docs/mssql-patch.md 4.3); empty: every online one.
	Databases []string `json:"databases,omitempty"`
}

// ValidLocalPath accepts an absolute directory other than the root: /backup on Linux, or a
// drive path such as D:\dba-backup on Windows hosts (docs/windows-mssql.md 5.2). No "..".
func ValidLocalPath(p string) bool {
	if strings.Contains(p, "..") {
		return false
	}
	if strings.HasPrefix(p, "/") {
		return strings.Trim(p, "/") != ""
	}
	if len(p) >= 4 && (p[0]|0x20 >= 'a' && p[0]|0x20 <= 'z') && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return strings.Trim(p[3:], "\\/") != ""
	}
	return false
}

// LocationOf is the params' location, s3 by default.
func (p BackupParams) LocationOf() string {
	if p.Location == "" {
		return LocationS3
	}
	return p.Location
}

// LocalPathOf is the params' local directory, /backup by default.
func (p BackupParams) LocalPathOf() string {
	if p.LocalPath == "" {
		return DefaultLocalPath
	}
	return p.LocalPath
}

// CheckLocation checks the location fields.
func (p BackupParams) CheckLocation() error {
	switch p.LocationOf() {
	case LocationS3, LocationLocal, LocationBoth:
	default:
		return fmt.Errorf("location must be %s, %s or %s", LocationS3, LocationLocal, LocationBoth)
	}
	if p.LocalPath != "" && !ValidLocalPath(p.LocalPath) {
		return fmt.Errorf("local_path %q must be an absolute directory other than /", p.LocalPath)
	}
	if p.LocalKeep < 0 || p.LocalKeep > 100 {
		return errors.New("local_keep must be 0..100")
	}
	if p.LocalMaxGB < 0 || p.LocalMaxGB > MaxLocalGB {
		return fmt.Errorf("local_max_gb must be 0 (no cap) or 1..%d", MaxLocalGB)
	}
	return nil
}

// Caps of the local directories (0 means no cap).
const (
	MaxLocalGB = 1000000 // backups: 1 PB
	MaxLocalMB = 1000000 // file copies: 1 TB
)

// LocalMaxBytes is the cap of the local backups in bytes (0 none).
func (p BackupParams) LocalMaxBytes() int64 { return int64(p.LocalMaxGB) << 30 }

// Labels are the kind, method, level and note a backup taken with these params records: a
// job's backup is manual unless the params say auto.
func (p BackupParams) Labels(m *Manifest, jobID string) {
	m.Kind, m.Method, m.Level, m.Note = p.Kind, MethodLogical, LevelFull, p.Note
	if p.Method == MethodPhysical {
		m.Method = MethodPhysical
	}
	if m.Kind == "" {
		m.Kind = BackupAuto
		if jobID != "" {
			m.Kind = BackupManual
		}
	}
}

// CheckMethod refuses what the agent cannot take yet: physical backups need Percona
// XtraBackup (docs/backup-redesign.md 4).
func (p BackupParams) CheckMethod() error {
	switch p.Method {
	case "", MethodLogical:
		return nil
	case MethodPhysical:
		if p.Level != "" && p.Level != LevelFull && p.Level != LevelIncremental {
			return fmt.Errorf("level must be %s or %s", LevelFull, LevelIncremental)
		}
		return nil
	}
	return fmt.Errorf("unknown method %q", p.Method)
}

// ErrManualIncremental refuses an incremental manual backup (docs/backup-redesign.md 3.2): it
// would apply on the automatic chain, which retention deletes without looking at manual
// backups, so it could no longer be restored while it is still listed.
var ErrManualIncremental = errors.New("a manual backup is always full: incremental backups are taken only by the server's automatic backups (backup policy mode incremental)")

// CheckManual refuses what a manual backup (a backup job) cannot be: incremental.
func (p BackupParams) CheckManual() error {
	if p.Level == LevelIncremental {
		return ErrManualIncremental
	}
	return nil
}

// Restore modes (DESIGN 7.5).
const (
	RestoreNewHost = "new-host" // the target holds no application schemas
	RestoreInPlace = "in-place" // replace the target's data (the old data directory is kept aside)
	RestorePartial = "partial"  // load some schemas or tables into the running server
	// RestoreRename restores SQL Server databases next to the originals as <db>_restored_<time>
	// (docs/windows-mssql.md 5.3).
	RestoreRename = "rename"
)

// RestoreParams are the params of a restore job.
type RestoreParams struct {
	Engine     string `json:"engine"`
	Mode       string `json:"mode"`
	BackupID   string `json:"backup_id"`
	SourceHost string `json:"source_host,omitempty"` // host the backup was taken on; default the target
	SourceEnv  Env    `json:"source_env,omitempty"`  // its env; default the target's (policy checks it)
	// Until replays the source's binary logs up to this time (PITR): events at or after it
	// are not applied. nil restores the backup point.
	Until *time.Time `json:"until,omitempty"`
	// Include lists schemas ("app") or tables ("app.t") for partial.
	Include []string `json:"include,omitempty"`
	Threads int      `json:"threads,omitempty"` // default 4
	// Location picks the copy to restore from: local (on the backup's own host only) or s3
	// (Storage, Resolved by the controller). Empty: the agent's bucket, as before.
	Location  string   `json:"location,omitempty"`
	Storage   string   `json:"storage,omitempty"`
	Resolved  *Storage `json:"resolved,omitempty"`
	LocalPath string   `json:"local_path,omitempty"`
	// MaskSet names the rules that mask the restored data (docs/masking.md); the controller
	// copies them into Mask. A prod backup restored on a stg or dev server needs a MaskSet or
	// NoMask.
	MaskSet string     `json:"mask_set,omitempty"`
	NoMask  bool       `json:"no_mask,omitempty"`
	Mask    []MaskRule `json:"mask,omitempty"`
}

// RestoreResult is the result of a restore job.
type RestoreResult struct {
	Engine    string     `json:"engine"`
	Mode      string     `json:"mode"`
	BackupID  string     `json:"backup_id"`
	Source    string     `json:"source"`               // s3://bucket/prefix
	DataBytes int64      `json:"data_bytes,omitempty"` // the backup's data size (manifest)
	Until     *time.Time `json:"until,omitempty"`
	Binlogs   int        `json:"binlogs,omitempty"` // binary log files replayed
	Oplogs    int        `json:"oplogs,omitempty"`  // oplog chunks replayed (MongoDB)
	// Backfill is the table point-in-time replay of a partial restore (MySQL, pt-binlog-backfill).
	Backfill     *BackfillResult `json:"backfill,omitempty"`
	OldDatadir   string          `json:"old_datadir,omitempty"` // the replaced data, to delete when no longer needed
	OldDirs      []string        `json:"old_dirs,omitempty"`    // every directory moved aside (data, binlog)
	GTIDExecuted string          `json:"gtid_executed,omitempty"`
	Schemas      int             `json:"schemas"` // application schemas after the restore
	// SQL Server (docs/windows-mssql.md 5.3): the databases restored (target names), the log
	// backups applied, the databases in-place renamed aside, and users without a login.
	Databases    []string `json:"databases,omitempty"`
	Logs         int      `json:"logs,omitempty"`
	OldDatabases []string `json:"old_databases,omitempty"`
	OrphanUsers  []string `json:"orphan_users,omitempty"`
	// Masked is what the masking after the restore changed (docs/masking.md 4).
	Masked *MaskResult `json:"masked,omitempty"`
}

// BackfillResult is what a table point-in-time restore replayed (docs/mysql-ops.md 4).
type BackfillResult struct {
	Tables     string `json:"tables"`           // pt-binlog-backfill --include
	Statements int    `json:"statements"`       // row changes applied
	Verify     string `json:"verify,omitempty"` // verify's last line
}

// SourceObject is an object of another env's backup, listed for a restore job (DESIGN 3.4).
type SourceObject struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"last_modified"`
}

// SourceList is one page of a restore job's source listing; Next continues it.
type SourceList struct {
	Objects []SourceObject `json:"objects"`
	Next    string         `json:"next,omitempty"`
}

// SourceURL is a presigned GET of one object of a restore job's source.
type SourceURL struct {
	URL     string    `json:"url"`
	Expires time.Time `json:"expires"`
}

// Config file changes (DESIGN 8.2).
const (
	ConfigInitial  = "initial" // first seen (after install, or when the history started)
	ConfigModified = "modified"
	ConfigCreated  = "created" // back after deleted
	ConfigDeleted  = "deleted"
	// ConfigCopied is a copy taken on request, not because the file changed: a manual conf
	// backup, or the copy a backup is taken with on a server whose conf backup is off
	// (docs/conf-backup-redesign.md 4).
	ConfigCopied = "copied"
)

// ConfigSnapshot is one copy of an engine's configuration file in the bucket:
// backups/<env>/<host>/<engine>/config/<file>/history/<ts>-<sha8>.json and current.json.
type ConfigSnapshot struct {
	Engine     string    `json:"engine"` // the engine whose server file this is; "" for other files
	Path       string    `json:"path"`
	Package    string    `json:"package,omitempty"` // "" in older copies: the engine
	Format     string    `json:"format,omitempty"`  // ini, yaml, env, text; "" in older copies: the engine's
	SHA256     string    `json:"sha256"`            // of Content; "" when deleted
	Size       int64     `json:"size"`              // of the file on disk
	Mode       string    `json:"mode"`
	MTime      time.Time `json:"mtime"`
	DetectedAt time.Time `json:"detected_at"`
	CheckedAt  time.Time `json:"checked_at"` // current.json: the last check that found it so
	Change     string    `json:"change"`
	JobID      string    `json:"job_id"`           // the job that held the instance at the time; "" = by hand
	Content    string    `json:"content"`          // the file with its secrets masked
	Key        string    `json:"key"`              // the history key of this copy
	Kind       string    `json:"kind,omitempty"`   // ConfAuto ("" in older copies), ConfManual or ConfBackup
	SetID      string    `json:"set_id,omitempty"` // the manual conf backup it belongs to
}

// ConfigChange is what the agent reports when a file changes (POST /v1/agents/{id}/config-changes).
type ConfigChange struct {
	Engine     string    `json:"engine"` // "" for a file that is not an engine's server file
	Path       string    `json:"path"`
	Package    string    `json:"package,omitempty"` // catalog package, or "_extra"; "" from older agents: the engine
	Format     string    `json:"format,omitempty"`
	Change     string    `json:"change"`
	OldKey     string    `json:"old_key,omitempty"` // the previous copy; "" for initial
	NewKey     string    `json:"new_key"`
	SHA256     string    `json:"sha256"`
	JobID      string    `json:"job_id,omitempty"`
	DetectedAt time.Time `json:"detected_at"`
	Kind       string    `json:"kind,omitempty"`   // "" or ConfAuto: a change; ConfManual, ConfBackup: change is copied
	SetID      string    `json:"set_id,omitempty"` // ConfManual: the manual conf backup
	// Where the copy was written (docs/conf-backup-redesign.md 8): Location s3 ("" from older
	// agents), local or both; Storage the named S3 storage ("" the agent's bucket); LocalPath
	// the local directory. Copy is the copy itself when it has no S3 copy (local): the
	// controller keeps it to show it without asking the agent.
	Location  string          `json:"location,omitempty"`
	Storage   string          `json:"storage,omitempty"`
	LocalPath string          `json:"local_path,omitempty"`
	Copy      *ConfigSnapshot `json:"copy,omitempty"`
	// Bytes is the size of the copy as written (0 from older agents).
	Bytes int64 `json:"bytes,omitempty"`
}

// ConfigEntry is one row of a host's config history.
type ConfigEntry struct {
	Key        string    `json:"key"`
	DetectedAt time.Time `json:"detected_at"`
	Change     string    `json:"change"`
	SHA256     string    `json:"sha256"`
	JobID      string    `json:"job_id,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	SetID      string    `json:"set_id,omitempty"`
	Package    string    `json:"package,omitempty"`
	Path       string    `json:"path,omitempty"`
	Location   string    `json:"location,omitempty"` // where it is kept: s3:default, local:/backup/conf, ...
}

// ConfRef is one file's copy in a DB backup's conf set.
type ConfRef struct {
	Package string `json:"package"`
	Path    string `json:"path"`
	Key     string `json:"key"`
	SHA256  string `json:"sha256"`
}

// ConfFile is a file whose copies a host has (GET /v1/conf/files).
type ConfFile struct {
	Package string    `json:"package"`
	Path    string    `json:"path"`
	Engine  string    `json:"engine,omitempty"`
	Copies  int       `json:"copies"`
	Last    time.Time `json:"last"`
	Change  string    `json:"change"` // of the last copy
	Deleted bool      `json:"deleted,omitempty"`
	// What the agent reports it can copy (Inventory.ConfFiles): Format, and Missing when the file
	// is a catalog path not on the disk. Reported is false for a file known from copies only.
	Format   string `json:"format,omitempty"`
	Reported bool   `json:"reported,omitempty"`
	Missing  bool   `json:"missing,omitempty"`
	// Rule is the server policy's rule of this file (zero: the server's settings).
	Rule ConfFileRule `json:"rule"`
}

// ConfigDiff compares two copies.
type ConfigDiff struct {
	From    ConfigEntry    `json:"from"`
	To      ConfigEntry    `json:"to"`
	Options []ConfigOption `json:"options"`           // option by option
	Unified string         `json:"unified,omitempty"` // line by line, when asked
	Lines   string         `json:"lines,omitempty"`   // a text file's line counts (no options)
	Error   string         `json:"error,omitempty"`   // a copy could not be parsed: options are missing
}

// ConfigOption is one option that differs (kind added, removed or changed).
type ConfigOption struct {
	Key  string `json:"key"`
	Old  string `json:"old,omitempty"`
	New  string `json:"new,omitempty"`
	Kind string `json:"kind"`
}

// Kinds of conf copies (docs/conf-backup-redesign.md 4).
const (
	ConfAuto   = "auto"   // the file changed (policy on); retention applies
	ConfManual = "manual" // a manual conf backup; stays until the backup is deleted
	ConfBackup = "backup" // taken with a backup on a server whose conf backup is off; kept with it
)

// Notify levels of a conf policy for a change made by hand.
const (
	ConfNotifyDefault = ""    // warning in prod, info elsewhere
	ConfNotifyOff     = "off" // audit log only
	ConfNotifyInfo    = "info"
	ConfNotifyWarning = "warning"
)

// ConfPolicy is a server's conf backup settings (docs/conf-backup-redesign.md 5). Off until
// someone turns it on; servers that kept the history before the redesign were moved over on.
type ConfPolicy struct {
	Env         Env    `json:"env"`
	Hostname    string `json:"hostname"`
	Enabled     bool   `json:"enabled"`
	IntervalMin int    `json:"interval_min"` // how often the files are compared, 1..60
	KeepDays    int    `json:"keep_days"`    // automatic copies older than this go...
	KeepMin     int    `json:"keep_min"`     // ...except the newest KeepMin of each file
	Notify      string `json:"notify"`       // ConfNotify*
	// Off are the packages whose files are not watched (docs/conf-backup-redesign.md 5.1).
	Off []string `json:"off,omitempty"`
	// ExtraPaths are more files or globs under /etc/ (3.2); ExtraKeys more key fragments to mask.
	ExtraPaths []string `json:"extra_paths,omitempty"`
	ExtraKeys  []string `json:"extra_keys,omitempty"`
	// Files are the rules of single files (docs/conf-backup-redesign.md 5.5): a file turned off,
	// or its own notify level and retention. A file without a rule follows the server's policy.
	Files []ConfFileRule `json:"files,omitempty"`
	// Location is where the copies go (docs/conf-backup-redesign.md 8): s3 (default), local or
	// both. Storage names the S3 storage ("" the agent's bucket), Resolved is that storage
	// (filled in for the agent); LocalPath is the local directory (default /backup/conf) and
	// LocalKeep how many automatic copies of each file stay there (default 10). LocalMaxMB caps
	// the server's copies there (0 none): past it the oldest automatic copies go, never a
	// file's newest one nor a manual or backup copy still named.
	Location   string    `json:"location,omitempty"`
	Storage    string    `json:"storage,omitempty"`
	LocalPath  string    `json:"local_path,omitempty"`
	LocalKeep  int       `json:"local_keep,omitempty"`
	LocalMaxMB int       `json:"local_max_mb,omitempty"`
	Resolved   *Storage  `json:"resolved,omitempty"`
	UpdatedBy  string    `json:"updated_by,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
	Builtin    bool      `json:"builtin,omitempty"` // never set: the default
}

// ConfFileRule is the policy of one file (by absolute path) where it differs from the server's.
type ConfFileRule struct {
	Path     string `json:"path"`
	Off      bool   `json:"off,omitempty"`       // not copied: no automatic or manual file backups
	Notify   string `json:"notify,omitempty"`    // ConfNotify*; "" the server's
	KeepDays int    `json:"keep_days,omitempty"` // 0 the server's
	KeepMin  int    `json:"keep_min,omitempty"`  // 0 the server's
}

// Empty says the rule changes nothing.
func (r ConfFileRule) Empty() bool {
	return !r.Off && r.Notify == "" && r.KeepDays == 0 && r.KeepMin == 0
}

// Rule is the rule of the file at path (the zero rule when it has none).
func (p ConfPolicy) Rule(path string) ConfFileRule {
	for _, r := range p.Files {
		if r.Path == path {
			return r
		}
	}
	return ConfFileRule{Path: path}
}

// FileOff says the file at path is not copied.
func (p ConfPolicy) FileOff(path string) bool { return p.Rule(path).Off }

// NotifyOf is the notify level of a change to the file at path.
func (p ConfPolicy) NotifyOf(path string) string {
	if r := p.Rule(path); r.Notify != "" {
		return r.Notify
	}
	return p.Notify
}

// KeepOf is the retention of the automatic copies of the file at path.
func (p ConfPolicy) KeepOf(path string) (days, keepMin int) {
	r := p.Rule(path)
	days, keepMin = p.KeepDays, p.KeepMin
	if r.KeepDays > 0 {
		days = r.KeepDays
	}
	if r.KeepMin > 0 {
		keepMin = r.KeepMin
	}
	return days, keepMin
}

// DefaultConfPolicy is the policy of a server nobody has set: off.
func DefaultConfPolicy(env Env, host string) ConfPolicy {
	return ConfPolicy{Env: env, Hostname: host, IntervalMin: 5, KeepDays: 400, KeepMin: 10, Builtin: true,
		Location: LocationS3, LocalPath: DefaultConfLocalPath, LocalKeep: DefaultConfLocalKeep}
}

// Local file backups (docs/conf-backup-redesign.md 8, 9).
const (
	DefaultConfLocalPath = "/backup/conf"
	DefaultConfLocalKeep = 10
)

// LocationOf is the policy's location, s3 by default.
func (p ConfPolicy) LocationOf() string {
	if p.Location == "" {
		return LocationS3
	}
	return p.Location
}

// LocalPathOf is the policy's local directory, /backup/conf by default.
func (p ConfPolicy) LocalPathOf() string {
	if p.LocalPath == "" {
		return DefaultConfLocalPath
	}
	return p.LocalPath
}

// LocalKeepOf is how many automatic copies of each file stay in the local directory.
func (p ConfPolicy) LocalKeepOf() int {
	if p.LocalKeep <= 0 {
		return DefaultConfLocalKeep
	}
	return p.LocalKeep
}

// CheckLocation checks the location fields.
func (p ConfPolicy) CheckLocation() error {
	switch p.LocationOf() {
	case LocationS3, LocationLocal, LocationBoth:
	default:
		return fmt.Errorf("location must be %s, %s or %s", LocationS3, LocationLocal, LocationBoth)
	}
	if p.LocalPath != "" && (!ValidLocalPath(p.LocalPath) || len(p.LocalPath) > 200 || strings.ContainsAny(p.LocalPath, " \t\n")) {
		return fmt.Errorf("local_path %q must be an absolute directory other than /", p.LocalPath)
	}
	if p.LocalKeep < 0 || p.LocalKeep > 1000 {
		return errors.New("local_keep must be 0 (default 10) or 1..1000")
	}
	if p.LocalMaxMB < 0 || p.LocalMaxMB > MaxLocalMB {
		return fmt.Errorf("local_max_mb must be 0 (no cap) or 1..%d", MaxLocalMB)
	}
	if p.Storage != "" && p.LocationOf() == LocationLocal {
		return errors.New("storage names an S3 storage: location local has none")
	}
	return nil
}

// Interval is how often the agent compares the files.
func (p ConfPolicy) Interval() time.Duration {
	if p.IntervalMin < 1 {
		return 5 * time.Minute
	}
	return time.Duration(p.IntervalMin) * time.Minute
}

// ConfCopy is the controller's record of one copy (conf_copies).
type ConfCopy struct {
	Key        string     `json:"key"`
	Env        Env        `json:"env"`
	Hostname   string     `json:"hostname"`
	Engine     string     `json:"engine"` // "" for a file that is not an engine's server file
	Package    string     `json:"package"`
	Path       string     `json:"path"`
	Kind       string     `json:"kind"`
	SetID      string     `json:"set_id,omitempty"`
	Change     string     `json:"change"`
	JobID      string     `json:"job_id,omitempty"`
	SHA256     string     `json:"sha256"`
	DetectedAt time.Time  `json:"detected_at"`
	DeletedAt  *time.Time `json:"deleted_at,omitempty"`
	// Location is where the copy is kept now: s3 (also for copies recorded before locations),
	// local or both; Storage the named S3 storage ("" the default bucket), LocalPath the local
	// directory on the host.
	Location  string `json:"location"`
	Storage   string `json:"storage,omitempty"`
	LocalPath string `json:"local_path,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"` // the copy's size (0: recorded before sizes)
	// Snapshot is the copy itself, kept for a copy with no S3 copy (local only).
	Snapshot *ConfigSnapshot `json:"-"`
}

// LocationName is how the copy's location is shown: s3:default, s3:archive, local, local + s3.
func (c ConfCopy) LocationName() string {
	s3 := "s3:default"
	if c.Storage != "" {
		s3 = "s3:" + c.Storage
	}
	switch c.Location {
	case LocationLocal:
		return "local:" + c.LocalPath
	case LocationBoth:
		return "local:" + c.LocalPath + " + " + s3
	}
	return s3
}

// HasS3 says whether the copy has an S3 copy.
func (c ConfCopy) HasS3() bool { return c.Location != LocationLocal }

// HasLocal says whether the copy has a local copy on its host.
func (c ConfCopy) HasLocal() bool { return c.Location == LocationLocal || c.Location == LocationBoth }

// ConfSet is a manual conf backup: every watched file of a server copied at once, with a note.
type ConfSet struct {
	ID        string     `json:"id"`
	Env       Env        `json:"env"`
	Hostname  string     `json:"hostname"`
	Note      string     `json:"note"`
	JobID     string     `json:"job_id,omitempty"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedBy string     `json:"deleted_by,omitempty"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	Copies    []ConfCopy `json:"copies,omitempty"` // filled in by the controller
}

// ConfBackupRequest asks for a manual conf backup (POST /v1/conf/backups).
type ConfBackupRequest struct {
	Hostname string `json:"hostname"`
	Note     string `json:"note"`
}

// ConfBackupParams are the params of a conf_backup job.
type ConfBackupParams struct {
	SetID string `json:"set_id"`
	Note  string `json:"note"`
	// Change is set for a change's first step: a server with no conf file yet (an install)
	// succeeds with no copies.
	Change string `json:"change,omitempty"`
}

// ConfDeleteParams are the params of a conf_delete job: the local copies the agent deletes
// (retention past local_keep, a deleted manual file backup).
type ConfDeleteParams struct {
	Copies []ConfDeleteRef `json:"copies"`
}

// ConfDeleteRef is one local copy: its key under the local directory Dir.
type ConfDeleteRef struct {
	Key string `json:"key"`
	Dir string `json:"dir"`
}

// ConfDeleteResult lists the keys a conf_delete job deleted (or found gone).
type ConfDeleteResult struct {
	Deleted []string `json:"deleted"`
}

// ConfRestoreRequest writes a file back from one of its copies (POST /v1/conf/restores,
// docs/conf-backup-redesign.md 13).
type ConfRestoreRequest struct {
	Hostname string `json:"hostname"`
	Key      string `json:"key"`               // the copy
	Restart  bool   `json:"restart,omitempty"` // and restart the package's service
	Confirm  string `json:"confirm,omitempty"` // prod: the host name
}

// ConfRestoreParams are the params of a conf_restore job: the copy as the controller read it
// (masked), checked against its sha256 by the agent.
type ConfRestoreParams struct {
	Key     string `json:"key"`
	Path    string `json:"path"`             // "" in older engine copies: the engine's file
	Engine  string `json:"engine,omitempty"` // an engine's server file
	Package string `json:"package,omitempty"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
	Restart bool   `json:"restart,omitempty"`
	// SetID is the manual file backup the agent copies the file as it is now into first
	// (note "복원 전: <key>")
	SetID string `json:"set_id"`
}

// ConfRestoreResult is the result of a conf_restore job.
type ConfRestoreResult struct {
	Path      string `json:"path"`
	Changed   bool   `json:"changed"`          // false: the file was already the copy
	Before    string `json:"before,omitempty"` // the copy of the file as it was, in the set
	Unit      string `json:"unit,omitempty"`   // restarted
	Restarted bool   `json:"restarted,omitempty"`
}

// ConfBackupResult is the result of a conf_backup job.
type ConfBackupResult struct {
	Copies []ConfigEntry `json:"copies"`
}

// ConfPolicyApply sets the named fields of Policy on several servers (POST /v1/conf-policies/apply).
// Fields are enabled, interval_min, keep_days, keep_min, notify (empty: these), off, extra_paths,
// extra_keys, files, location, storage, local_path, local_keep and local_max_mb.
type ConfPolicyApply struct {
	Hosts  []string   `json:"hosts"`
	Policy ConfPolicy `json:"policy"`
	Fields []string   `json:"fields,omitempty"`
}

// RestoreTestParams are the params of a restore_test job (DESIGN 8): a backup of SourceHost
// is restored onto the job's host, a test server, verified and timed against the RTO target.
type RestoreTestParams struct {
	Engine     string `json:"engine"`
	SourceHost string `json:"source_host"`
	SourceEnv  Env    `json:"source_env,omitempty"` // default the target's
	// BackupID is filled in by the controller when the job is created: the newest successful
	// backup of SourceHost unless one is given.
	BackupID string     `json:"backup_id,omitempty"`
	Until    *time.Time `json:"until,omitempty"` // also replay the shipped logs up to this time
	Threads  int        `json:"threads,omitempty"`
	// the copy to restore from, as in RestoreParams (filled in by the controller)
	Location  string   `json:"location,omitempty"`
	Storage   string   `json:"storage,omitempty"`
	Resolved  *Storage `json:"resolved,omitempty"`
	LocalPath string   `json:"local_path,omitempty"`
}

// RestoreTestResult is the result of a restore_test job.
type RestoreTestResult struct {
	RestoreResult
	Source      string  `json:"source_host"`
	Seconds     float64 `json:"seconds"`            // restore and checks, the measured RTO
	GBPerHour   float64 `json:"gb_per_hour"`        // data_bytes over seconds
	RTOTarget   float64 `json:"rto_target_seconds"` // RTOTarget for the engine and size
	RTOExceeded bool    `json:"rto_exceeded"`
}

// RTOTarget is the restore time objective of a database of dataBytes (DESIGN 8.1). Above 1TB
// it is best effort; 24 hours is what the alert compares against.
func RTOTarget(engine string, dataBytes int64) time.Duration {
	const gb = int64(1) << 30
	switch {
	case dataBytes <= 500*gb:
		return 4 * time.Hour
	case dataBytes <= 1024*gb && engine == EngineMongoDB:
		return 12 * time.Hour
	case dataBytes <= 1024*gb:
		return 8 * time.Hour
	}
	return 24 * time.Hour
}

// Retention is a GFS policy: the newest backup of each of the last Daily days, Weekly ISO
// weeks and Monthly months is kept (DESIGN 8).
type Retention struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

// BackupPolicy is the recurring backup of an engine on the hosts of an env, or on one host
// (Hostname set: an override of the env's policy). The agent runs it itself (D5).
type BackupPolicy struct {
	Env       Env       `json:"env"`
	Hostname  string    `json:"hostname,omitempty"`
	Engine    string    `json:"engine"`
	Enabled   bool      `json:"enabled"` // automatic backups
	Method    string    `json:"method"`  // logical or physical
	Mode      string    `json:"mode"`    // full, or incremental (full on FullDay, increments between)
	Cron      string    `json:"cron"`    // in TZ
	TZ        string    `json:"tz"`
	Threads   int       `json:"threads"`
	Retention Retention `json:"retention"`
	// PITR ships the binary logs (oplogs) of the host so that a restore can stop at any time.
	PITR bool `json:"pitr"`
	// BinlogDays keeps shipped binary logs (oplogs) this many days, and never those the oldest
	// kept backup needs for PITR.
	BinlogDays int `json:"binlog_days"`
	// Location is where automatic backups go: s3 (default), local or both. Storage names the
	// S3 storage ("" the agent's bucket); LocalPath the directory (default /backup); LocalKeep
	// the full backups kept there (default 2). Binary logs (oplogs) always go to the agent's
	// bucket.
	Location  string `json:"location,omitempty"`
	Storage   string `json:"storage,omitempty"`
	LocalPath string `json:"local_path,omitempty"`
	LocalKeep int    `json:"local_keep,omitempty"`
	// LocalMaxGB caps the engine's automatic backups in LocalPath (0 none): past it the agent
	// deletes the oldest, never the newest full one with its incrementals.
	LocalMaxGB int `json:"local_max_gb,omitempty"`
	// IncrCron takes physical incremental backups between the full ones (mode incremental),
	// at most IncrMax in a row before a full one.
	IncrCron string `json:"incr_cron,omitempty"`
	IncrMax  int    `json:"incr_max,omitempty"`
	// Resolved is the named storage, filled in for the agent.
	Resolved  *Storage  `json:"resolved,omitempty"`
	UpdatedBy string    `json:"updated_by,omitempty"` // "" for the built-in default
	UpdatedAt time.Time `json:"updated_at"`
}

// DefaultBackupPolicy applies to a host whose backups were never set (docs/backup-redesign.md
// 7): automatic backups and PITR off. The other values are what the settings page starts
// from: logical full daily at 03:00 KST, 7 daily, 4 weekly and 12 monthly, binlogs 7 days.
func DefaultBackupPolicy(env Env, engine string) BackupPolicy {
	return BackupPolicy{Env: env, Engine: engine, Method: DefaultBackupMethod(engine), Mode: LevelFull,
		Cron: "0 3 * * *", TZ: "Asia/Seoul", Threads: 4,
		Retention: Retention{Daily: 7, Weekly: 4, Monthly: 12}, BinlogDays: 7,
		Location: LocationS3, LocalPath: DefaultLocalPath, LocalKeep: 2, IncrCron: "0 */6 * * *", IncrMax: 13}
}

// DefaultBackupMethod is the engine's backup method when the settings name none: native
// (BACKUP DATABASE) for SQL Server, physical for PostgreSQL (PITR starts from pg_basebackup,
// docs/postgresql.md PG6), logical for the others.
func DefaultBackupMethod(engine string) string {
	switch engine {
	case EngineMSSQL:
		return MethodNative
	case EnginePostgreSQL:
		return MethodPhysical
	}
	return MethodLogical
}

// RetentionResult reports a retention run.
type RetentionResult struct {
	At            time.Time `json:"at"`
	Backups       int       `json:"backups_deleted"`
	BinlogObjects int       `json:"binlog_objects_deleted"`
	ConfigObjects int       `json:"config_objects_deleted"`
	Kept          int       `json:"backups_kept"`
}

// ---------- web UI accounts (docs/webui.md 4.1) ----------

// WebUser is a web UI account as dbactl lists it.
type WebUser struct {
	User               string     `json:"user"`
	Disabled           bool       `json:"disabled"`
	MustChangePassword bool       `json:"must_change_password"`
	Enrolled           bool       `json:"totp_enrolled"`
	LockedUntil        *time.Time `json:"locked_until,omitempty"`
	LastLoginAt        *time.Time `json:"last_login_at,omitempty"`
	Sessions           int        `json:"sessions"`
	CreatedBy          string     `json:"created_by"`
	CreatedAt          time.Time  `json:"created_at"`
}

// WebUserRequest creates a web account for an operator who already has a role.
type WebUserRequest struct {
	User string `json:"user"`
}

// WebUserResetRequest sets a new temporary password; TOTP also clears the authenticator.
type WebUserResetRequest struct {
	TOTP bool `json:"totp,omitempty"`
}

// WebUserPassword carries a temporary password, shown once.
type WebUserPassword struct {
	User         string `json:"user"`
	TempPassword string `json:"temp_password"`
}

// AuditEntry is one audit log row (GET /v1/audit).
type AuditEntry struct {
	ID     int64           `json:"id"`
	Time   time.Time       `json:"time"`
	Actor  string          `json:"actor"`
	Action string          `json:"action"`
	Target string          `json:"target,omitempty"`
	Env    Env             `json:"env,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// PITRRange is a span of time a server can be restored to any point of (docs/webui.md 7).
type PITRRange struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// PITRInfo is what GET /v1/pitr reports for one server and engine.
type PITRInfo struct {
	Hostname string      `json:"hostname"`
	Env      Env         `json:"env"`
	Engine   string      `json:"engine"`
	Fulls    []time.Time `json:"fulls"`  // consistent full backups in the period
	Ranges   []PITRRange `json:"ranges"` // newest last; a gap between two is a hole in the logs
	// LastUpload is the newest log upload: the end of the last range, and roughly the lag.
	LastUpload *time.Time `json:"last_upload,omitempty"`
	Error      string     `json:"error,omitempty"`
	// Databases are SQL Server's ranges per database (docs/windows-mssql.md 8): each FULL
	// database has its own log chain, and Ranges above is where all of them reach.
	Databases []PITRDB `json:"databases,omitempty"`
}

// PITRDB is one SQL Server database's point-in-time range.
type PITRDB struct {
	Name   string      `json:"name"`
	Ranges []PITRRange `json:"ranges"`
}

// Server changes (docs/server-edit.md): actions on the programs of one server, run in order.
const (
	ActionInstall = "install"
	ActionUpdate  = "update"
	ActionRemove  = "remove"
	ActionStop    = "stop"
	ActionStart   = "start"
	// ActionMajor moves an engine, tool or exporter to another major (docs/major-upgrade.md 6)
	ActionMajor = "major"
	// ActionConfig sets engine options with config_apply (docs/config-apply.md 11): a change
	// step, so a rollout can set the same options on many servers.
	ActionConfig = "config"

	ChangeNow         = "now"
	ChangeMaintenance = "maintenance"

	ChangePending   = "pending"
	ChangeRunning   = "running"
	ChangeSucceeded = "succeeded"
	ChangeFailed    = "failed"
	ChangeCanceled  = "canceled"
	ChangeExpired   = "expired"
	ChangeDenied    = "denied"
)

// ChangeItem is what the operator chose for one program.
type ChangeItem struct {
	// Program: mysql, mongodb (engines), dba-agent, a tool package (mysql-shell,
	// mongodb-tools, mongosh) or an exporter name (node_exporter).
	Program        string            `json:"program"`
	Action         string            `json:"action"`
	Version        string            `json:"version,omitempty"`
	Repo           string            `json:"repo,omitempty"` // engine install: mysql84; major: the target repository
	AllowDowngrade bool              `json:"allow_downgrade,omitempty"`
	Settings       map[string]string `json:"settings,omitempty"` // engine install; config: the options to set
	// Restart lets the config action restart the engine when an option needs it
	// (docs/config-apply.md 11).
	Restart bool `json:"restart,omitempty"`
}

// ChangeRequest asks for a change (POST /v1/changes, ?dry_run=1 only plans it).
type ChangeRequest struct {
	Hostname string       `json:"hostname"`
	Items    []ChangeItem `json:"items"`
	When     string       `json:"when"` // now | maintenance
	Confirm  string       `json:"confirm,omitempty"`
	// ConfBackup takes a manual file backup as the change's first step (the web review's
	// "변경 전 파일백업", on by default there and in dbactl; docs/conf-backup-redesign.md 4.2)
	ConfBackup bool `json:"conf_backup,omitempty"`
	// DBBackup takes a manual DB backup of each engine the change updates or upgrades, before
	// that step (off by default; docs/major-upgrade.md 6.2)
	DBBackup bool `json:"db_backup,omitempty"`
}

// ActionConfBackup is the action of a change's file backup step.
const ActionConfBackup = "conf_backup"

// ActionDBBackup is the action of a change's DB backup step (docs/major-upgrade.md 6.2).
const ActionDBBackup = "db_backup"

// PlanStep is one job of a planned change.
type PlanStep struct {
	Step    int             `json:"step"`
	Program string          `json:"program"`
	Action  string          `json:"action"`
	Type    string          `json:"type"` // job type
	Params  json.RawMessage `json:"params,omitempty"`
	From    string          `json:"from,omitempty"` // installed version
	To      string          `json:"to,omitempty"`   // chosen version
	// MinLeftMinutes is how much of the window must be left for the step to start.
	MinLeftMinutes int    `json:"min_left_minutes"`
	Impact         string `json:"impact,omitempty"`
	// Auto says why the step was added without being chosen (removing an engine removes
	// its exporters and tools).
	Auto string `json:"auto,omitempty"`
}

// ChangePlan is a change as it would be created.
type ChangePlan struct {
	Hostname    string     `json:"hostname"`
	Env         Env        `json:"env"`
	When        string     `json:"when"`
	Window      string     `json:"window"` // the server's maintenance window
	NotBefore   time.Time  `json:"not_before"`
	NotAfter    time.Time  `json:"not_after"` // end of the window (now + 4h for now)
	InWindow    bool       `json:"in_window,omitempty"`
	Steps       []PlanStep `json:"steps"`
	MinRole     Role       `json:"min_role,omitempty"`
	NeedConfirm bool       `json:"need_confirm,omitempty"`
	// Blocks are reasons the change cannot be created; empty when it can.
	Blocks  []string `json:"blocks,omitempty"`
	Command string   `json:"command,omitempty"` // the same change as a dbactl command
}

// Change is a created change with its jobs.
type Change struct {
	ID         string       `json:"id"`
	RolloutID  string       `json:"rollout_id,omitempty"` // set when a rollout made it
	AgentID    string       `json:"agent_id"`
	Hostname   string       `json:"hostname"`
	Env        Env          `json:"env"`
	CreatedBy  string       `json:"created_by"`
	CreatedAt  time.Time    `json:"created_at"`
	When       string       `json:"when"`
	NotBefore  time.Time    `json:"not_before"`
	NotAfter   time.Time    `json:"not_after"`
	State      string       `json:"state"`
	Message    string       `json:"message,omitempty"`
	FinishedAt *time.Time   `json:"finished_at,omitempty"`
	Items      []ChangeItem `json:"items"`
	Steps      []PlanStep   `json:"steps"`
	Jobs       []Job        `json:"jobs,omitempty"` // by step
}

// ChangeDone reports whether a change state is final.
func ChangeDone(state string) bool {
	switch state {
	case ChangeSucceeded, ChangeFailed, ChangeCanceled, ChangeExpired, ChangeDenied:
		return true
	}
	return false
}

// ServiceParams are the params of a service job: stop (disable --now) or start a program.
type ServiceParams struct {
	Program string `json:"program"` // mysql, mongodb or an exporter name
	Action  string `json:"action"`  // stop | start
}

// RemoveParams are the params of tool_remove, exporter_remove and engine_remove.
type RemoveParams struct {
	Program string `json:"program"` // tool package, exporter name or engine
}

// ToolInstallParams are the params of tool_install.
type ToolInstallParams struct {
	Tool    string `json:"tool"`
	Version string `json:"version,omitempty"` // default: the newest
}

// Rollout states (docs/package-view.md 6).
const (
	RolloutRunning   = "running" // some of its changes are not done
	RolloutSucceeded = "succeeded"
	RolloutFailed    = "failed"   // a change did not succeed
	RolloutCanceled  = "canceled" // canceled by an operator
)

// RolloutDone reports whether a rollout state is final.
func RolloutDone(state string) bool { return state != RolloutRunning && state != "" }

// RolloutRequest is one package action on many servers (POST /v1/rollouts): one change per
// server, run within the rollout's limits.
type RolloutRequest struct {
	Program        string `json:"program"`
	Action         string `json:"action"`
	Version        string `json:"version,omitempty"`
	Repo           string `json:"repo,omitempty"`
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
	// Settings and Restart are the config action's options (docs/config-apply.md 11).
	Settings map[string]string `json:"settings,omitempty"`
	Restart  bool              `json:"restart,omitempty"`
	Hosts    []string          `json:"hosts"`
	When     string            `json:"when"` // now | maintenance (each server's own window)
	// MaxParallel is how many servers run at once (default 1).
	MaxParallel int `json:"max_parallel,omitempty"`
	// ContinueOnFailure keeps the other servers going when one fails; by default the
	// servers that have not started are canceled.
	ContinueOnFailure bool `json:"continue_on_failure,omitempty"`
	// NoEnvOrder lets envs overlap; by default dev finishes before stg, stg before prod.
	NoEnvOrder bool   `json:"no_env_order,omitempty"`
	Confirm    string `json:"confirm,omitempty"` // the envs that need a confirmation, e.g. "prod"
}

// RolloutTarget is one server of a planned rollout.
type RolloutTarget struct {
	ChangePlan
	// Excluded says why the server is left out; empty when it takes part.
	Excluded string `json:"excluded,omitempty"`
}

// RolloutPlan is a rollout as it would be created.
type RolloutPlan struct {
	RolloutRequest
	Targets []RolloutTarget `json:"targets"`
	// Included is how many targets take part.
	Included int `json:"included"`
	// ConfirmWith is what Confirm must be ("" when no confirmation is needed).
	ConfirmWith string `json:"confirm_with,omitempty"`
	// Blocks are reasons the whole rollout cannot be created.
	Blocks  []string `json:"blocks,omitempty"`
	Command string   `json:"command,omitempty"`
}

// Rollout is a created rollout with its changes.
type Rollout struct {
	ID                string     `json:"id"`
	Program           string     `json:"program"`
	Action            string     `json:"action"`
	Version           string     `json:"version,omitempty"`
	Repo              string     `json:"repo,omitempty"`
	When              string     `json:"when"`
	MaxParallel       int        `json:"max_parallel"`
	ContinueOnFailure bool       `json:"continue_on_failure,omitempty"`
	NoEnvOrder        bool       `json:"no_env_order,omitempty"`
	State             string     `json:"state"`
	Message           string     `json:"message,omitempty"`
	CreatedBy         string     `json:"created_by"`
	CreatedAt         time.Time  `json:"created_at"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	// Excluded are the servers left out when it was created, with the reason.
	Excluded map[string]string `json:"excluded,omitempty"`
	Changes  []Change          `json:"changes,omitempty"` // dev first, then stg, prod
}

// MaintenanceRequest sets a server's maintenance window (PUT /v1/agents/{host}/maintenance).
type MaintenanceRequest struct {
	Window string `json:"window"` // HH:MM-HH:MM; empty: the default
}
