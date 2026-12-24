// Package logparse turns log records into ClickHouse rows (docs/log-collection.md 3, 6).
//
// A Framer groups lines into records (a slow log entry spans several lines); a Parser turns one
// record into zero or more rows. Rows marshal to the JSONEachRow form the ClickHouse tables of
// deploy/clickhouse/schema.sql take.
package logparse

import (
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
)

// Tables a row can go to (docs/log-collection.md 6.2). events is written by the controller only.
const (
	TableLogs    = "logs"
	TableSlow    = "slow_queries"
	TableQuery   = "query_events"
	TableChange  = "change_events"
	TableEvents  = "events"
	MaxLine      = 64 << 10 // one record, 4.4
	MaxStatement = 1 << 20  // a query or statement body, 4.4
)

// IngestTables are the tables agents (and the relay) may insert into.
var IngestTables = map[string]bool{TableLogs: true, TableSlow: true, TableQuery: true, TableChange: true}

// Query event kinds and the normalized login-failure op (11.4).
const (
	KindGeneral     = "general"
	KindAudit       = "audit"
	OpFailedConnect = "FAILED_CONNECT"
)

// Time marshals as the DateTime64(6) text ClickHouse reads in JSONEachRow.
type Time struct{ time.Time }

// MarshalJSON writes "2006-01-02 15:04:05.000000" in UTC.
func (t Time) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 28)
	b = append(b, '"')
	b = t.UTC().AppendFormat(b, "2006-01-02 15:04:05.000000")
	return append(b, '"'), nil
}

// UnmarshalJSON reads the form MarshalJSON writes.
func (t *Time) UnmarshalJSON(b []byte) error {
	s, err := strconv.Unquote(string(b))
	if err != nil {
		return err
	}
	v, err := time.ParseInLocation("2006-01-02 15:04:05.999999", s, time.UTC)
	t.Time = v
	return err
}

// Meta is the set of columns every table has.
type Meta struct {
	TS      Time   `json:"ts"`
	Env     string `json:"env"`
	Host    string `json:"host"`
	Managed bool   `json:"managed"`
	Engine  string `json:"engine"`
	Source  string `json:"source"`
	RowID   uint64 `json:"row_id"`
}

// Row is one row of one table.
type Row interface {
	Table() string
	Base() *Meta
}

// LogRow is a row of logs.
type LogRow struct {
	Meta
	Level     string            `json:"level"`
	Component string            `json:"component"`
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Attrs     map[string]string `json:"attrs"`
	Truncated bool              `json:"truncated"`
}

// SlowRow is a row of slow_queries.
type SlowRow struct {
	Meta
	User         string  `json:"user"`
	Client       string  `json:"client"`
	DB           string  `json:"db"`
	NS           string  `json:"ns"`
	Op           string  `json:"op"`
	DurationMS   float64 `json:"duration_ms"`
	LockMS       float64 `json:"lock_ms"`
	RowsSent     uint64  `json:"rows_sent"`
	RowsExamined uint64  `json:"rows_examined"`
	KeysExamined uint64  `json:"keys_examined"`
	Plan         string  `json:"plan"`
	Fingerprint  uint64  `json:"fingerprint"`
	FPText       string  `json:"fp_text"`
	Query        string  `json:"query"`
	Truncated    bool    `json:"truncated"`
}

// QueryRow is a row of query_events.
type QueryRow struct {
	Meta
	Kind        string `json:"kind"`
	User        string `json:"user"`
	Client      string `json:"client"`
	ConnID      uint64 `json:"conn_id"`
	QueryID     uint64 `json:"query_id"`
	Op          string `json:"op"`
	DB          string `json:"db"`
	Object      string `json:"object"`
	Retcode     int32  `json:"retcode"`
	Fingerprint uint64 `json:"fingerprint"`
	Query       string `json:"query"`
	Truncated   bool   `json:"truncated"`
}

// ChangeRow is a row of change_events.
type ChangeRow struct {
	Meta
	Kind      string `json:"kind"`
	Category  string `json:"category"`
	DB        string `json:"db"`
	Object    string `json:"object"`
	Op        string `json:"op"`
	Events    uint64 `json:"events"`
	Rows      uint64 `json:"rows"`
	Bytes     uint64 `json:"bytes"`
	Pos       string `json:"pos"`
	ConnID    uint64 `json:"conn_id"`
	Session   string `json:"session"`
	Statement string `json:"statement"`
	Truncated bool   `json:"truncated"`
}

func (r *LogRow) Table() string    { return TableLogs }
func (r *SlowRow) Table() string   { return TableSlow }
func (r *QueryRow) Table() string  { return TableQuery }
func (r *ChangeRow) Table() string { return TableChange }
func (m *Meta) Base() *Meta        { return m }

// RowID is the xxhash64 of parts joined by NUL (6.3): the same record read twice gets the same id.
func RowID(parts ...string) uint64 {
	d := xxhash.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = d.Write([]byte{0})
		}
		_, _ = d.WriteString(p)
	}
	return d.Sum64()
}

// Clip cuts s to at most max bytes on a rune boundary and says whether it cut.
func Clip(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	i := max
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i], true
}
