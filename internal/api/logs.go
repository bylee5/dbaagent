package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Log analysis (docs/log-collection.md): agents read logs and send rows to ClickHouse, through the
// controller's relay or directly.

// Local log sources (docs/log-collection.md 3.2).
const (
	LogSrcMySQLError    = "mysql_error"
	LogSrcMySQLSlow     = "mysql_slow"
	LogSrcMySQLGeneral  = "mysql_general"
	LogSrcMySQLAudit    = "mysql_audit"
	LogSrcMySQLBinlog   = "mysql_binlog" // change summary and security events (3.2, 11.1)
	LogSrcMongod        = "mongod"
	LogSrcMongoOplog    = "mongod_oplog" // change summary and security events (3.2, 11.1)
	LogSrcPostgreSQL    = "postgresql"   // the server log in log_directory (docs/postgresql.md 10)
	LogSrcJournalSystem = "journal:system"
	LogSrcJournalAgent  = "journal:dba-agent"
	// Windows (docs/windows-mssql.md 7)
	LogSrcMSSQLError = "mssql_error" // ERRORLOG (UTF-16LE)
	LogSrcMSSQLAgent = "mssql_agent" // SQLAGENT.OUT
	LogSrcMSSQLSlow  = "mssql_slow"  // the agent's XE session dba_agent_slow
	LogSrcMSSQLAudit = "mssql_audit" // an existing SQL Server Audit file target, read only
	LogSrcEventLog   = "eventlog"    // System and Application warnings and errors, Security 4625
)

// LogLocalSources are the local sources a policy may turn on, in display order.
var LogLocalSources = []string{LogSrcMySQLError, LogSrcMySQLSlow, LogSrcMySQLGeneral, LogSrcMySQLAudit, LogSrcMySQLBinlog,
	LogSrcMongod, LogSrcMongoOplog, LogSrcPostgreSQL, LogSrcJournalSystem, LogSrcJournalAgent,
	LogSrcMSSQLError, LogSrcMSSQLAgent, LogSrcMSSQLSlow, LogSrcMSSQLAudit, LogSrcEventLog}

// LogSourceEngine is the engine a local source belongs to; "" for OS sources.
func LogSourceEngine(src string) string {
	switch src {
	case LogSrcMySQLError, LogSrcMySQLSlow, LogSrcMySQLGeneral, LogSrcMySQLAudit, LogSrcMySQLBinlog:
		return EngineMySQL
	case LogSrcMongod, LogSrcMongoOplog:
		return EngineMongoDB
	case LogSrcPostgreSQL:
		return EnginePostgreSQL
	case LogSrcMSSQLError, LogSrcMSSQLAgent, LogSrcMSSQLSlow, LogSrcMSSQLAudit:
		return EngineMSSQL
	}
	return ""
}

// Sinks: where an agent sends rows (docs/log-collection.md 4.4, 5.1).
const (
	LogSinkRelay  = "relay"
	LogSinkDirect = "direct"
)

// Source states an agent reports (4.7).
const (
	LogStateOK      = "ok"
	LogStateWaiting = "waiting" // no file yet (engine stopped, general or audit off)
	LogStateFailing = "failing" // sending keeps failing; retried
	LogStateStopped = "stopped" // a 4xx the agent cannot fix by retrying
)

// LogMaxBatch is the largest compressed batch an agent sends and the relay takes (5.5).
const LogMaxBatch = 16 << 20

// LogPolicy is the local log policy of one server (5.2). A server without one sends nothing.
type LogPolicy struct {
	Env            Env       `json:"env"`
	Hostname       string    `json:"hostname"`
	Enabled        bool      `json:"enabled"`
	Sources        []string  `json:"sources"`
	BackfillHours  int       `json:"backfill_hours,omitempty"`    // first start reads this far back
	MaxLinesPerSec int       `json:"max_lines_per_sec,omitempty"` // per source; 0 = default (4.5)
	UpdatedBy      string    `json:"updated_by,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
	Builtin        bool      `json:"builtin,omitempty"` // never set: the default
}

// DefaultLogPolicy is the policy of a server nobody has set: off, with every local source chosen
// for when it is turned on. general and audit are read only where the engine writes them.
func DefaultLogPolicy(env Env, host string) LogPolicy {
	return LogPolicy{Env: env, Hostname: host, Sources: slices.Clone(LogLocalSources), Builtin: true}
}

// Validate checks a policy someone sent.
func (p LogPolicy) Validate() error {
	seen := map[string]bool{}
	for _, s := range p.Sources {
		if !slices.Contains(LogLocalSources, s) {
			return fmt.Errorf("source %q: one of %v", s, LogLocalSources)
		}
		if seen[s] {
			return fmt.Errorf("source %q twice", s)
		}
		seen[s] = true
	}
	if p.Enabled && len(p.Sources) == 0 {
		return errors.New("an enabled policy needs at least one source")
	}
	if p.BackfillHours < 0 || p.BackfillHours > 168 {
		return errors.New("backfill_hours: 0 to 168")
	}
	if p.MaxLinesPerSec != 0 && (p.MaxLinesPerSec < 100 || p.MaxLinesPerSec > 5000) {
		return errors.New("max_lines_per_sec: 0 (default) or 100 to 5000")
	}
	return nil
}

// LogSink is where the plan tells an agent to send (4.1). Password is set only for direct, in the
// mTLS response; the agent keeps it in memory.
type LogSink struct {
	Kind     string `json:"kind"`               // relay or direct
	URL      string `json:"url,omitempty"`      // ClickHouse HTTPS endpoint (direct)
	Database string `json:"database,omitempty"` // dba_logs_<env> (direct)
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	CAPEM    string `json:"ca_pem,omitempty"` // private CA of ClickHouse, if any
	Note     string `json:"note,omitempty"`   // why the agent cannot send yet (no password …)
}

// LogPlan is what an agent reads every minute (GET /v1/agents/{id}/log-plan).
type LogPlan struct {
	Env            Env      `json:"env"`
	Hostname       string   `json:"hostname"`
	Enabled        bool     `json:"enabled"`
	Sources        []string `json:"sources,omitempty"`
	BackfillHours  int      `json:"backfill_hours,omitempty"`
	MaxLinesPerSec int      `json:"max_lines_per_sec,omitempty"`
	Sink           LogSink  `json:"sink"`
	// Remote is set for a collector agent (7.3).
	Remote *LogRemotePlan `json:"remote,omitempty"`
}

// LogSourceStatus is the state of one source on one agent (4.7).
type LogSourceStatus struct {
	Source     string          `json:"source"`
	State      string          `json:"state"`
	File       string          `json:"file,omitempty"`
	LagSec     float64         `json:"lag_sec"`
	LastSentAt *time.Time      `json:"last_sent_at,omitempty"`
	Lines      int64           `json:"lines,omitempty"` // rows sent since the agent started
	Gaps       int             `json:"gaps,omitempty"`  // rotated files not read to the end
	Error      string          `json:"error,omitempty"`
	Cursor     json.RawMessage `json:"cursor,omitempty"` // remote sources (4.3)
}

// LogStatusReport is the body of POST /v1/agents/{id}/log-status.
// LogSrcMySQLAuditVars is the pseudo source whose cursor carries the server_audit variables a
// MySQL server runs with (11.2): reported, never changed.
const LogSrcMySQLAuditVars = "mysql_audit_vars"

type LogStatusReport struct {
	Sources []LogSourceStatus `json:"sources"`
}

// LogStatus is one stored source state (log_status).
type LogStatus struct {
	AgentID  string `json:"agent_id"`
	Env      Env    `json:"env"`
	Hostname string `json:"hostname"`
	LogSourceStatus
	UpdatedAt time.Time `json:"updated_at"`
}

// LogRelayResult is the relay's answer to a batch.
type LogRelayResult struct {
	Rows int `json:"rows"`
}

// LogSecretStatus says whether a ClickHouse password is in the vault; never the value.
type LogSecretStatus struct {
	Name    string     `json:"name"`
	Set     bool       `json:"set"`
	Version int        `json:"version,omitempty"`
	SetBy   string     `json:"set_by,omitempty"`
	SetAt   *time.Time `json:"set_at,omitempty"`
}
