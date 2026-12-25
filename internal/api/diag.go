package api

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// Diagnostic capture (docs/diag.md): RainGauge folded into the agent and controller.

// Trigger sources (docs/diag.md 4.2).
const (
	DiagSourceStatus       = "status"        // MySQL performance_schema.global_status
	DiagSourceReplicaLag   = "replica_lag"   // MySQL SHOW REPLICA STATUS Seconds_Behind_Source
	DiagSourceServerStatus = "server_status" // MongoDB serverStatus dotted path
	DiagSourceCPU          = "cpu"           // /proc/stat busy percent
	DiagSourcePGStat       = "pg_stat"       // PostgreSQL pg_stat_activity and pg_stat_database (DiagPGStatVars)
)

// DiagPGStatVars are the values of the pg_stat source: the agent reads them in one query
// (docs/postgresql.md 13). The last five are counters: use them with delta.
var DiagPGStatVars = []string{"connections", "active", "idle_in_xact", "lock_waits", "longest_xact",
	"xact_commit", "xact_rollback", "deadlocks", "temp_bytes", "tup_returned"}

// Capture states.
const (
	DiagOK      = "ok"
	DiagFailed  = "failed"
	DiagDeleted = "deleted"
)

// Notify levels of a diag policy.
const (
	DiagNotifyOff  = "off"
	DiagNotifyInfo = "info"
)

// DiagManualTrigger is the trigger name of a capture a person asked for.
const DiagManualTrigger = "manual"

// DiagMaxBundle is the largest compressed bundle the agent sends and the controller takes
// (docs/diag.md 6.2).
const DiagMaxBundle = 16 << 20

// DiagTrigger is one condition of a diag policy: Cycles samples in a row past Value.
type DiagTrigger struct {
	Name   string  `json:"name"`
	Source string  `json:"source"`
	Var    string  `json:"var,omitempty"` // status variable or serverStatus path
	Op     string  `json:"op"`            // ">" or "<"
	Value  float64 `json:"value"`
	Delta  bool    `json:"delta,omitempty"` // compare the change per second
	Cycles int     `json:"cycles"`
}

// DiagOptions are the optional files of a capture.
type DiagOptions struct {
	Lsof bool `json:"lsof,omitempty"`
	Pmap bool `json:"pmap,omitempty"`
}

// DiagPolicy is the diag capture policy of one engine on one server (docs/diag.md 4.1).
type DiagPolicy struct {
	Env         Env           `json:"env"`
	Hostname    string        `json:"hostname"`
	Engine      string        `json:"engine"`
	Enabled     bool          `json:"enabled"`
	IntervalSec int           `json:"interval_sec"`
	RunTimeSec  int           `json:"run_time_sec"`
	CooldownSec int           `json:"cooldown_sec"`
	MaxPerHour  int           `json:"max_per_hour"`
	KeepDays    int           `json:"keep_days"`
	Notify      string        `json:"notify"`
	Triggers    []DiagTrigger `json:"triggers"`
	Options     DiagOptions   `json:"options"`
	UpdatedBy   string        `json:"updated_by,omitempty"`
	UpdatedAt   time.Time     `json:"updated_at,omitempty"`
	Builtin     bool          `json:"builtin,omitempty"` // never set: the default
}

// DefaultDiagPolicy is the policy of an engine nobody has set: off, with RainGauge's triggers
// as a starting point (docs/diag.md 4.3).
func DefaultDiagPolicy(env Env, host, engine string) DiagPolicy {
	p := DiagPolicy{Env: env, Hostname: host, Engine: engine, IntervalSec: 1, RunTimeSec: 30, CooldownSec: 300,
		MaxPerHour: 4, KeepDays: 30, Notify: DiagNotifyInfo, Builtin: true}
	switch engine {
	case EngineMySQL:
		p.Triggers = []DiagTrigger{
			{Name: "replica_lag", Source: DiagSourceReplicaLag, Op: ">", Value: 10, Cycles: 10},
			{Name: "threads_running", Source: DiagSourceStatus, Var: "Threads_running", Op: ">", Value: 150, Cycles: 5},
			{Name: "cpu", Source: DiagSourceCPU, Op: ">", Value: 50, Cycles: 5},
			{Name: "threads_created", Source: DiagSourceStatus, Var: "Threads_created", Op: ">", Value: 100, Delta: true, Cycles: 5},
		}
	case EngineMongoDB:
		p.Triggers = []DiagTrigger{
			{Name: "connections_active", Source: DiagSourceServerStatus, Var: "connections.active", Op: ">", Value: 150, Cycles: 5},
			{Name: "queue", Source: DiagSourceServerStatus, Var: "globalLock.currentQueue.total", Op: ">", Value: 20, Cycles: 5},
			{Name: "cpu", Source: DiagSourceCPU, Op: ">", Value: 50, Cycles: 5},
		}
	case EnginePostgreSQL:
		p.Triggers = []DiagTrigger{
			{Name: "replica_lag", Source: DiagSourceReplicaLag, Op: ">", Value: 10, Cycles: 10},
			{Name: "active", Source: DiagSourcePGStat, Var: "active", Op: ">", Value: 100, Cycles: 5},
			{Name: "lock_waits", Source: DiagSourcePGStat, Var: "lock_waits", Op: ">", Value: 20, Cycles: 5},
			{Name: "cpu", Source: DiagSourceCPU, Op: ">", Value: 50, Cycles: 5},
		}
	}
	return p
}

// DiagTriggerPresets are the triggers offered when a policy is edited: the defaults first, then
// common others. The values of the others are examples to fit to the server.
func DiagTriggerPresets(engine string) []DiagTrigger {
	t := DefaultDiagPolicy(EnvDev, "", engine).Triggers
	switch engine {
	case EngineMySQL:
		t = append(t,
			DiagTrigger{Name: "threads_connected", Source: DiagSourceStatus, Var: "Threads_connected", Op: ">", Value: 1000, Cycles: 3},
			DiagTrigger{Name: "row_lock_waits", Source: DiagSourceStatus, Var: "Innodb_row_lock_current_waits", Op: ">", Value: 20, Cycles: 3},
			DiagTrigger{Name: "qps", Source: DiagSourceStatus, Var: "Questions", Op: ">", Value: 20000, Delta: true, Cycles: 3},
			DiagTrigger{Name: "slow_queries", Source: DiagSourceStatus, Var: "Slow_queries", Op: ">", Value: 10, Delta: true, Cycles: 5},
			DiagTrigger{Name: "aborted_connects", Source: DiagSourceStatus, Var: "Aborted_connects", Op: ">", Value: 10, Delta: true, Cycles: 3},
			DiagTrigger{Name: "tmp_disk_tables", Source: DiagSourceStatus, Var: "Created_tmp_disk_tables", Op: ">", Value: 50, Delta: true, Cycles: 5})
	case EngineMongoDB:
		t = append(t,
			DiagTrigger{Name: "connections", Source: DiagSourceServerStatus, Var: "connections.current", Op: ">", Value: 5000, Cycles: 3},
			DiagTrigger{Name: "queue_readers", Source: DiagSourceServerStatus, Var: "globalLock.currentQueue.readers", Op: ">", Value: 20, Cycles: 5},
			DiagTrigger{Name: "queue_writers", Source: DiagSourceServerStatus, Var: "globalLock.currentQueue.writers", Op: ">", Value: 20, Cycles: 5},
			DiagTrigger{Name: "qps", Source: DiagSourceServerStatus, Var: "opcounters.query", Op: ">", Value: 20000, Delta: true, Cycles: 3},
			DiagTrigger{Name: "page_faults", Source: DiagSourceServerStatus, Var: "extra_info.page_faults", Op: ">", Value: 100, Delta: true, Cycles: 5})
	case EnginePostgreSQL:
		t = append(t,
			DiagTrigger{Name: "connections", Source: DiagSourcePGStat, Var: "connections", Op: ">", Value: 500, Cycles: 3},
			DiagTrigger{Name: "idle_in_xact", Source: DiagSourcePGStat, Var: "idle_in_xact", Op: ">", Value: 20, Cycles: 5},
			DiagTrigger{Name: "longest_xact", Source: DiagSourcePGStat, Var: "longest_xact", Op: ">", Value: 600, Cycles: 3},
			DiagTrigger{Name: "deadlocks", Source: DiagSourcePGStat, Var: "deadlocks", Op: ">", Value: 1, Delta: true, Cycles: 1},
			DiagTrigger{Name: "tps", Source: DiagSourcePGStat, Var: "xact_commit", Op: ">", Value: 20000, Delta: true, Cycles: 3})
	}
	return t
}

// DiagVars are common variables (MySQL global status) and serverStatus paths, offered as a list
// when a trigger is edited; any other name may be typed.
func DiagVars(engine string) []string {
	if engine == EnginePostgreSQL {
		return append([]string(nil), DiagPGStatVars...)
	}
	if engine == EngineMongoDB {
		return []string{"connections.current", "connections.active", "connections.available",
			"globalLock.currentQueue.total", "globalLock.currentQueue.readers", "globalLock.currentQueue.writers",
			"globalLock.activeClients.total", "globalLock.activeClients.readers", "globalLock.activeClients.writers",
			"opcounters.query", "opcounters.insert", "opcounters.update", "opcounters.delete", "opcounters.getmore", "opcounters.command",
			"extra_info.page_faults", "asserts.user", "metrics.queryExecutor.scanned", "metrics.queryExecutor.scannedObjects",
			"wiredTiger.cache.bytes currently in the cache", "wiredTiger.cache.tracked dirty bytes in the cache"}
	}
	return []string{"Threads_running", "Threads_connected", "Threads_created", "Connections", "Questions",
		"Com_select", "Com_insert", "Com_update", "Com_delete", "Slow_queries", "Select_full_join", "Created_tmp_disk_tables",
		"Innodb_row_lock_current_waits", "Innodb_row_lock_waits", "Innodb_buffer_pool_wait_free", "Innodb_buffer_pool_pages_dirty",
		"Innodb_rows_read", "Aborted_connects", "Aborted_clients", "Table_locks_waited"}
}

var (
	diagTriggerName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	diagStatusVar   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	diagPath        = regexp.MustCompile(`^[A-Za-z0-9_$][A-Za-z0-9_$ .-]{0,199}$`)
)

// Validate checks a policy before it is stored or used.
func (p DiagPolicy) Validate() error {
	if p.Engine != EngineMySQL && p.Engine != EngineMongoDB && p.Engine != EnginePostgreSQL {
		return fmt.Errorf("engine %q: mysql, mongodb or postgresql", p.Engine)
	}
	for _, r := range []struct {
		name     string
		v, lo, h int
	}{{"interval_sec", p.IntervalSec, 1, 60}, {"run_time_sec", p.RunTimeSec, 5, 300},
		{"cooldown_sec", p.CooldownSec, 60, 86400}, {"max_per_hour", p.MaxPerHour, 1, 60}, {"keep_days", p.KeepDays, 1, 90}} {
		if r.v < r.lo || r.v > r.h {
			return fmt.Errorf("%s %d: %d..%d", r.name, r.v, r.lo, r.h)
		}
	}
	if p.Notify != DiagNotifyOff && p.Notify != DiagNotifyInfo {
		return fmt.Errorf("notify %q: off or info", p.Notify)
	}
	if len(p.Triggers) > 10 {
		return errors.New("at most 10 triggers")
	}
	if p.Enabled && len(p.Triggers) == 0 {
		return errors.New("an enabled policy needs a trigger")
	}
	seen := map[string]bool{}
	for _, t := range p.Triggers {
		if err := t.validate(p.Engine); err != nil {
			return fmt.Errorf("trigger %q: %w", t.Name, err)
		}
		if seen[t.Name] {
			return fmt.Errorf("trigger %q twice", t.Name)
		}
		seen[t.Name] = true
	}
	return nil
}

func (t DiagTrigger) validate(engine string) error {
	if !diagTriggerName.MatchString(t.Name) || t.Name == DiagManualTrigger {
		return errors.New("name: a-z, 0-9 and _, up to 32, starting with a letter, not manual")
	}
	if t.Op != ">" && t.Op != "<" {
		return fmt.Errorf("op %q: > or <", t.Op)
	}
	if t.Cycles < 1 || t.Cycles > 100 {
		return fmt.Errorf("cycles %d: 1..100", t.Cycles)
	}
	switch t.Source {
	case DiagSourceStatus:
		if engine != EngineMySQL || !diagStatusVar.MatchString(t.Var) {
			return errors.New("status: a MySQL status variable name")
		}
	case DiagSourceReplicaLag:
		if (engine != EngineMySQL && engine != EnginePostgreSQL) || t.Var != "" || t.Delta {
			return errors.New("replica_lag: MySQL or PostgreSQL, no var, no delta")
		}
	case DiagSourceServerStatus:
		if engine != EngineMongoDB || !diagPath.MatchString(t.Var) {
			return errors.New("server_status: a MongoDB serverStatus path")
		}
	case DiagSourcePGStat:
		if engine != EnginePostgreSQL || !slices.Contains(DiagPGStatVars, t.Var) {
			return fmt.Errorf("pg_stat: PostgreSQL, var one of %v", DiagPGStatVars)
		}
	case DiagSourceCPU:
		if t.Var != "" || t.Delta {
			return errors.New("cpu: no var, no delta")
		}
	default:
		return fmt.Errorf("source %q", t.Source)
	}
	return nil
}

// DiagFile is a file of a capture bundle.
type DiagFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// DiagCapture is what the agent reports of a capture (docs/diag.md 5.5), with the bundle.
type DiagCapture struct {
	ID         string             `json:"id"`
	Engine     string             `json:"engine"`
	Trigger    string             `json:"trigger"`          // a trigger name, or "manual"
	Values     map[string]float64 `json:"values,omitempty"` // every trigger's value when it fired
	JobID      string             `json:"job_id,omitempty"`
	Note       string             `json:"note,omitempty"`
	Status     string             `json:"status"` // ok or failed
	Message    string             `json:"message,omitempty"`
	Stopped    string             `json:"stopped,omitempty"` // why the collection ended early: disk, size
	StartedAt  time.Time          `json:"started_at"`
	FinishedAt time.Time          `json:"finished_at"`
	Size       int64              `json:"size"`
	SHA256     string             `json:"sha256,omitempty"`
	Files      []DiagFile         `json:"files,omitempty"`
	Dropped    []string           `json:"dropped,omitempty"` // files left out to fit DiagMaxBundle
	Errors     []string           `json:"errors,omitempty"`
	Data       []byte             `json:"data,omitempty"` // the tar.gz

	// set by the controller
	AgentID    string     `json:"agent_id,omitempty"`
	Hostname   string     `json:"hostname,omitempty"`
	Env        Env        `json:"env,omitempty"`
	RecordedAt time.Time  `json:"recorded_at,omitzero"`
	DeletedAt  *time.Time `json:"deleted_at,omitempty"`
}

// DiagCaptureRequest asks for a capture now: POST /v1/diag/captures (a diag_capture job).
type DiagCaptureRequest struct {
	Hostname   string `json:"hostname"`
	Engine     string `json:"engine"`
	RunTimeSec int    `json:"run_time_sec,omitempty"`
	Note       string `json:"note,omitempty"`
}

// DiagSearchFile is one file's matches of GET /v1/diag/captures/{id}/search.
type DiagSearchFile struct {
	File  string         `json:"file"`
	Lines []DiagGrepLine `json:"lines"`
	Full  bool           `json:"full,omitempty"` // the line limit cut the matches
}

// DiagGrepLine is a matching or context line; Line 0 with Text "--" separates groups.
type DiagGrepLine struct {
	Line  int    `json:"line"`
	Text  string `json:"text"`
	Match bool   `json:"match"`
}

// DiagCaptureIDRe is the form of a capture ID: the agent's start time in UTC and 6 hex digits.
var DiagCaptureIDRe = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{6}$`)

// DiagMaxRunTimeSec bounds run_time_sec of a policy and of a diag_capture job.
const DiagMaxRunTimeSec = 300

// DiagCaptureParams are the params of a diag_capture job.
type DiagCaptureParams struct {
	Engine     string `json:"engine"`
	RunTimeSec int    `json:"run_time_sec,omitempty"` // 0 the policy's
	Note       string `json:"note,omitempty"`
}

// DiagCaptureResult is the result of a diag_capture job.
type DiagCaptureResult struct {
	CaptureID string     `json:"capture_id"`
	Size      int64      `json:"size"`
	Files     []DiagFile `json:"files"`
	Stopped   string     `json:"stopped,omitempty"`
	Errors    []string   `json:"errors,omitempty"`
}
