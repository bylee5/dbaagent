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
	LogEventDiag       = "diag"
	LogEventController = "controller_log"
)

// LogExportKinds are the kinds read from the metadata database, in export order.
var LogExportKinds = []string{LogEventJob, LogEventAudit, LogEventConfChange, LogEventAlert, LogEventDiag}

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

// LogSearchRow is one row of GET /v1/logs/search.
type LogSearchRow struct {
	TS        time.Time         `json:"ts"`
	Env       Env               `json:"env"`
	Host      string            `json:"host"`
	Source    string            `json:"source"`
	Level     string            `json:"level"`
	Component string            `json:"component,omitempty"`
	Code      string            `json:"code,omitempty"`
	Message   string            `json:"message"`
	Attrs     map[string]string `json:"attrs,omitempty"`
}

// LogSlowGroup is one fingerprint of GET /v1/logs/slow.
type LogSlowGroup struct {
	Fingerprint string    `json:"fingerprint"` // decimal UInt64
	Text        string    `json:"text"`        // fp_text; "" when hidden (9)
	Count       uint64    `json:"count"`
	TotalMS     float64   `json:"total_ms"`
	P95MS       float64   `json:"p95_ms"`
	First       time.Time `json:"first"`
	Last        time.Time `json:"last"`
	Host        string    `json:"host"`
	DB          string    `json:"db,omitempty"`
}

// LogSlowRow is one slow query of GET /v1/logs/slow?fingerprint=.
type LogSlowRow struct {
	TS           time.Time `json:"ts"`
	Host         string    `json:"host"`
	User         string    `json:"user,omitempty"`
	Client       string    `json:"client,omitempty"`
	DB           string    `json:"db,omitempty"`
	DurationMS   float64   `json:"duration_ms"`
	LockMS       float64   `json:"lock_ms"`
	RowsSent     uint64    `json:"rows_sent"`
	RowsExamined uint64    `json:"rows_examined"`
	Query        string    `json:"query,omitempty"` // "" when hidden (9)
}

// LogQueryRow is one row of GET /v1/logs/queries.
type LogQueryRow struct {
	TS      time.Time `json:"ts"`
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
}

// LogQueryGroup is one group of GET /v1/logs/queries?group=client|user.
type LogQueryGroup struct {
	Key   string    `json:"key"`
	Count uint64    `json:"count"`
	Hosts uint64    `json:"hosts"`
	Users uint64    `json:"users"`
	Last  time.Time `json:"last"`
}

// LogChangeRow is one row of GET /v1/logs/changes.
type LogChangeRow struct {
	TS        time.Time `json:"ts"`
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
}

// LogQueryResult is what the search API returns. Hidden says the prod statement bodies were
// left out: the caller is not an operator of prod (9).
type LogQueryResult struct {
	Logs    []LogSearchRow  `json:"logs,omitempty"`
	Slow    []LogSlowGroup  `json:"slow,omitempty"`
	SlowRow []LogSlowRow    `json:"slow_rows,omitempty"`
	Queries []LogQueryRow   `json:"queries,omitempty"`
	Groups  []LogQueryGroup `json:"groups,omitempty"`
	Changes []LogChangeRow  `json:"changes,omitempty"`
	Hidden  bool            `json:"hidden,omitempty"`
	More    bool            `json:"more,omitempty"`
}
