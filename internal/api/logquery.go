package api

import "time"

// Log analysis L4 (docs/log-collection.md 5.4, 8, 9, 11.4): controller events, the search API and
// login-failure exceptions.

// LogEvent is one controller event bound for the events table (8). Pos is where the export
// stands after it.
type LogEvent struct {
	TS     time.Time         `json:"ts"`
	Env    Env               `json:"env,omitempty"` // "" global
	Host   string            `json:"host,omitempty"`
	Kind   string            `json:"kind"`
	Ref    string            `json:"ref"`
	Actor  string            `json:"actor,omitempty"`
	Action string            `json:"action,omitempty"`
	State  string            `json:"state,omitempty"`
	Text   string            `json:"text,omitempty"`
	Attrs  map[string]string `json:"attrs,omitempty"`
	Key    string            `json:"key"` // the metadata row's key, for row_id
	Pos    string            `json:"-"`
}

// Controller event kinds (8).
const (
	LogEventJob        = "job"
	LogEventAudit      = "audit"
	LogEventConfChange = "conf_change"
	LogEventAlert      = "alert"
	LogEventDiag       = "diag" // old rows only: exported until D6, diag_captures is in ClickHouse itself
	LogEventController = "controller_log"
)

// LogExportKinds are the kinds read from the metadata database, in export order.
var LogExportKinds = []string{LogEventJob, LogEventAudit, LogEventConfChange, LogEventAlert}

// LogAuthException leaves known repeated login failures out of the surge alert (11.4).
type LogAuthException struct {
	ID        int64     `json:"id"`
	Env       Env       `json:"env"`
	Host      string    `json:"host,omitempty"`   // "" every server of env
	User      string    `json:"user,omitempty"`   // "" every user
	Client    string    `json:"client,omitempty"` // "" every address
	Note      string    `json:"note,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// LogAuthExceptionRequest is the body of POST /v1/log-auth-exceptions.
type LogAuthExceptionRequest struct {
	Env     Env    `json:"env"`
	Host    string `json:"host,omitempty"`
	User    string `json:"user,omitempty"`
	Client  string `json:"client,omitempty"`
	Note    string `json:"note,omitempty"`
	Expires string `json:"expires"` // 7d, 12h, or an RFC 3339 time
}

// LogAuthExceptionMaxDays bounds how long an exception lasts.
const LogAuthExceptionMaxDays = 90

// Matches says whether the exception covers a failure.
func (e LogAuthException) Matches(env Env, host, user, client string, now time.Time) bool {
	return e.Env == env && now.Before(e.ExpiresAt) && (e.Host == "" || e.Host == host) &&
		(e.User == "" || e.User == user) && (e.Client == "" || e.Client == client)
}

// LogQueryLimit is the page size of the search API (9).
const LogQueryLimit = 100

// LogQueryMaxDays bounds the period of one search (9).
const LogQueryMaxDays = 7

// LogNorm is the fingerprint and digest of a row (docs/log-collection.md 6.4). Digest is the
// pt-query-digest query ID without "0x" (32 upper-case hex); both are "" on rows written before
// C1 (NormVer 0). The fingerprint of a prod statement is hidden like its body (9).
type LogNorm struct {
	Fingerprint string `json:"fingerprint,omitempty"`
	Digest      string `json:"digest,omitempty"`
	NormVer     uint8  `json:"norm_ver,omitempty"`
}

// LogSearchRow is one row of GET /v1/logs/search (the logs table).
type LogSearchRow struct {
	TS        time.Time `json:"ts"`
	Env       Env       `json:"env"`
	Host      string    `json:"host"`
	Source    string    `json:"source"`
	Level     string    `json:"level"`
	Component string    `json:"component,omitempty"`
	Code      string    `json:"code,omitempty"`
	Message   string    `json:"message"`
	LogNorm
	Attrs map[string]string `json:"attrs,omitempty"`
}

// LogSlowRow is one row of GET /v1/logs/slow.
type LogSlowRow struct {
	TS           time.Time `json:"ts"`
	Env          Env       `json:"env"`
	Host         string    `json:"host"`
	Source       string    `json:"source"`
	User         string    `json:"user,omitempty"`
	Client       string    `json:"client,omitempty"`
	DB           string    `json:"db,omitempty"`
	NS           string    `json:"ns,omitempty"`
	Op           string    `json:"op,omitempty"`
	DurationMS   float64   `json:"duration_ms"`
	LockMS       float64   `json:"lock_ms"`
	RowsSent     uint64    `json:"rows_sent"`
	RowsExamined uint64    `json:"rows_examined"`
	Query        string    `json:"query,omitempty"` // "" when hidden (9)
	LogNorm
}

// LogQueryRow is one row of GET /v1/logs/queries.
type LogQueryRow struct {
	TS      time.Time `json:"ts"`
	Env     Env       `json:"env"`
	Host    string    `json:"host"`
	Source  string    `json:"source"`
	Kind    string    `json:"kind"`
	User    string    `json:"user,omitempty"`
	Client  string    `json:"client,omitempty"`
	ConnID  uint64    `json:"conn_id,omitempty"`
	Op      string    `json:"op"`
	DB      string    `json:"db,omitempty"`
	Object  string    `json:"object,omitempty"`
	Retcode int32     `json:"retcode"`
	Query   string    `json:"query,omitempty"` // "" when hidden (9)
	LogNorm
}

// LogChangeRow is one row of GET /v1/logs/changes.
type LogChangeRow struct {
	TS        time.Time `json:"ts"`
	Env       Env       `json:"env"`
	Host      string    `json:"host"`
	Source    string    `json:"source"`
	Kind      string    `json:"kind"`
	Category  string    `json:"category,omitempty"`
	DB        string    `json:"db,omitempty"`
	Object    string    `json:"object,omitempty"`
	Op        string    `json:"op"`
	Events    uint64    `json:"events"`
	Rows      uint64    `json:"rows"`
	Bytes     uint64    `json:"bytes"`
	Pos       string    `json:"pos,omitempty"`
	ConnID    uint64    `json:"conn_id,omitempty"`
	Session   string    `json:"session,omitempty"`
	Statement string    `json:"statement,omitempty"` // "" when hidden (9)
	LogNorm
}

// LogQueryResult is what the search API returns: the rows of one table, newest first. Hidden
// says prod statement bodies were left out (the caller is not an operator of prod) or, with a
// search word on bodies, prod was not searched. SQL is the same search written for the
// ClickHouse client, to copy (never run by the controller for the caller).
type LogQueryResult struct {
	Logs    []LogSearchRow `json:"logs,omitempty"`
	Slow    []LogSlowRow   `json:"slow,omitempty"`
	Queries []LogQueryRow  `json:"queries,omitempty"`
	Changes []LogChangeRow `json:"changes,omitempty"`
	Hidden  bool           `json:"hidden,omitempty"`
	More    bool           `json:"more,omitempty"`
	SQL     string         `json:"sql,omitempty"`
}

// LogVolume is one server and source of GET /v1/logs/volume: rows by hour over the last 24
// hours (oldest first, 24 numbers) and today's (KST) rows and body bytes, from ClickHouse.
type LogVolume struct {
	Env       Env      `json:"env"`
	Host      string   `json:"host"`
	Source    string   `json:"source"`
	Hourly    []uint64 `json:"hourly"`
	LastHour  uint64   `json:"last_hour"`
	TodayRows uint64   `json:"today_rows"`
	TodayByte uint64   `json:"today_bytes"`
}

// LogStorageTable is one table of GET /v1/logs/storage (system.parts and system.tables).
type LogStorageTable struct {
	Database     string     `json:"database"`
	Table        string     `json:"table"`
	Env          Env        `json:"env,omitempty"`
	Rows         uint64     `json:"rows"`
	Bytes        uint64     `json:"bytes"`              // on disk, compressed
	Uncompressed uint64     `json:"uncompressed_bytes"` // data before compression
	Parts        uint64     `json:"parts"`
	Oldest       *time.Time `json:"oldest,omitempty"`
	TTL          string     `json:"ttl,omitempty"`
	Daily        []LogDaily `json:"daily,omitempty"` // the last 30 days by partition
}

// LogDaily is the rows of one day's partition.
type LogDaily struct {
	Day   string `json:"day"` // YYYY-MM-DD (or YYYY-MM for monthly tables)
	Rows  uint64 `json:"rows"`
	Bytes uint64 `json:"bytes"`
}
