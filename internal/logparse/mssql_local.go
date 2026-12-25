package logparse

import (
	"encoding/json"
	"time"
)

// Formats of the local Windows sources (docs/windows-mssql.md 7).
const (
	// FormatMSSQLSlow is one event of the agent's XE session dba_agent_slow as JSON (7.2).
	FormatMSSQLSlow = "mssql_slow"
	// SourceEventLog is the local Windows event log source: its records are event XML.
	SourceEventLog = "eventlog"
)

// MSSQLSlowEvent is the JSON the XE reader makes of one sql_batch_completed or rpc_completed.
type MSSQLSlowEvent struct {
	TS           time.Time `json:"ts"`
	Event        string    `json:"event"`
	DurationUS   int64     `json:"duration_us"`
	CPUUS        int64     `json:"cpu_us"`
	LogicalReads uint64    `json:"logical_reads"`
	RowCount     uint64    `json:"row_count"`
	User         string    `json:"user"`
	Client       string    `json:"client"`
	DB           string    `json:"db"`
	Statement    string    `json:"statement"`
}

type mssqlSlow struct{ src Source }

func (p *mssqlSlow) Parse(rec Record) ([]Row, bool) {
	var e MSSQLSlowEvent
	if err := json.Unmarshal([]byte(rec.Text), &e); err != nil || e.TS.IsZero() {
		return p.src.raw(rec), false
	}
	r := &SlowRow{Meta: p.src.meta(e.TS, rec.Key, TableSlow), User: e.User, Client: e.Client, DB: e.DB,
		Op: e.Event, DurationMS: float64(e.DurationUS) / 1000, LockMS: 0, RowsSent: e.RowCount,
		KeysExamined: e.LogicalReads, Plan: ""}
	r.Query, r.Truncated = Clip(e.Statement, MaxStatement)
	r.Truncated = r.Truncated || rec.Truncated
	if e.CPUUS > 0 {
		r.Plan = "cpu_ms=" + jsonNum(float64(e.CPUUS)/1000)
	}
	return []Row{r}, true
}

func jsonNum(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}
