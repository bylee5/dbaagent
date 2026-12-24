package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// LogExportStore feeds the controller event export (docs/log-collection.md 8) and keeps the
// login-failure exceptions (11.4).
type LogExportStore interface {
	// ListLogExport lists up to limit events of kind after pos ("" from the start), oldest
	// first. job, audit and alert positions are row ids; conf_change and diag positions are
	// LogExportTimePos values.
	ListLogExport(ctx context.Context, kind, pos string, limit int) ([]api.LogEvent, error)
	// GetLogExportCursor returns the stored position of kind, ErrNotFound if none.
	GetLogExportCursor(ctx context.Context, kind string) (string, error)
	PutLogExportCursor(ctx context.Context, kind, pos string, at time.Time) error
	// ClaimLogExport makes owner the one controller that exports, for ttl: it succeeds when no
	// one holds the lease, owner holds it, or the holder's lease ran out.
	ClaimLogExport(ctx context.Context, owner string, now time.Time, ttl time.Duration) (bool, error)

	// AddLogAuthException stores an exception and returns its ID.
	AddLogAuthException(ctx context.Context, e api.LogAuthException) (int64, error)
	// ListLogAuthExceptions lists every exception, expired ones included, by ID.
	ListLogAuthExceptions(ctx context.Context) ([]api.LogAuthException, error)
	DeleteLogAuthException(ctx context.Context, id int64) (api.LogAuthException, error)
}

const logExportLease = "_lease"

// LogExportTimePos is the position of a time-keyed kind: the row's time and key.
func LogExportTimePos(t time.Time, key string) string {
	return t.UTC().Format(time.RFC3339Nano) + "|" + key
}

// ParseLogExportTimePos reads a LogExportTimePos; "" is the start.
func ParseLogExportTimePos(pos string) (time.Time, string, error) {
	if pos == "" {
		return time.Time{}, "", nil
	}
	ts, key, ok := strings.Cut(pos, "|")
	if !ok {
		return time.Time{}, "", fmt.Errorf("export position %q", pos)
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	return t.UTC(), key, err
}

func parseIDPos(pos string) (int64, error) {
	if pos == "" {
		return 0, nil
	}
	return strconv.ParseInt(pos, 10, 64)
}

func exportLimit(n int) int {
	if n <= 0 || n > 1000 {
		return 1000
	}
	return n
}

func jobEvent(j api.Job, seq int64, e api.JobEvent) api.LogEvent {
	attrs := map[string]string{"type": j.Type}
	if j.ChangeID != "" {
		attrs["change_id"] = j.ChangeID
	}
	if e.Progress > 0 {
		attrs["progress"] = strconv.FormatFloat(e.Progress, 'f', 2, 64)
	}
	return api.LogEvent{TS: e.Time.UTC(), Env: j.Env, Host: j.Hostname, Kind: api.LogEventJob, Ref: j.ID, Actor: j.CreatedBy,
		Action: j.Type, State: string(e.State), Text: e.Message, Attrs: attrs, Key: strconv.FormatInt(seq, 10),
		Pos: strconv.FormatInt(seq, 10)}
}

func auditEvent(e AuditEntry) api.LogEvent {
	attrs := map[string]string{}
	if len(e.Params) > 0 && string(e.Params) != "null" {
		attrs["params"] = string(e.Params)
	}
	return api.LogEvent{TS: e.Time.UTC(), Env: e.Env, Kind: api.LogEventAudit, Ref: e.Target, Actor: e.Actor, Action: e.Action,
		Attrs: attrs, Key: strconv.FormatInt(e.ID, 10), Pos: strconv.FormatInt(e.ID, 10)}
}

func alertEvent(a api.AlertRecord) api.LogEvent {
	return api.LogEvent{TS: a.At.UTC(), Env: a.Env, Kind: api.LogEventAlert, Ref: strconv.FormatInt(a.ID, 10), Action: a.Severity,
		State: a.Status, Text: a.Text, Key: strconv.FormatInt(a.ID, 10), Pos: strconv.FormatInt(a.ID, 10)}
}

func confEvent(c api.ConfCopy) api.LogEvent {
	attrs := map[string]string{"path": c.Path, "file_kind": c.Kind}
	if c.Engine != "" {
		attrs["engine"] = c.Engine
	}
	if c.JobID != "" {
		attrs["job_id"] = c.JobID
	}
	return api.LogEvent{TS: c.DetectedAt.UTC(), Env: c.Env, Host: c.Hostname, Kind: api.LogEventConfChange, Ref: c.Key,
		Action: c.Change, Text: c.Path, Attrs: attrs, Key: c.Key, Pos: LogExportTimePos(c.DetectedAt, c.Key)}
}

func diagEvent(d api.DiagCapture) api.LogEvent {
	attrs := map[string]string{"engine": d.Engine}
	if d.JobID != "" {
		attrs["job_id"] = d.JobID
	}
	for k, v := range d.Values {
		attrs["value."+k] = strconv.FormatFloat(v, 'g', -1, 64)
	}
	text := d.Message
	if text == "" {
		text = d.Note
	}
	return api.LogEvent{TS: d.StartedAt.UTC(), Env: d.Env, Host: d.Hostname, Kind: api.LogEventDiag, Ref: d.ID, Action: d.Trigger,
		State: d.Status, Text: text, Attrs: attrs, Key: d.ID, Pos: LogExportTimePos(d.RecordedAt, d.ID)}
}
