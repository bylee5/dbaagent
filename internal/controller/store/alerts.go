package store

import (
	"context"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// AlertStore keeps the alert log (DESIGN 9.6): every notification the controller sends and
// how its delivery ended.
type AlertStore interface {
	// AddAlert records a notification and returns its ID.
	AddAlert(ctx context.Context, a api.AlertRecord) (int64, error)
	// FinishAlert records how a notification's delivery ended.
	FinishAlert(ctx context.Context, id int64, status, channel string, attempts int, errText string, at time.Time) error
	// ListAlerts lists the newest first.
	ListAlerts(ctx context.Context, f AlertFilter) ([]api.AlertRecord, error)
	// PurgeAlerts deletes the rows older than before and returns how many, with their summaries.
	PurgeAlerts(ctx context.Context, before time.Time) (int, error)
	// GetAlert reads one row; ErrNotFound when there is none.
	GetAlert(ctx context.Context, id int64) (api.AlertRecord, error)
	// SetAlertThread records where Slack posted the notification (bot token delivery).
	SetAlertThread(ctx context.Context, id int64, channel, ts string) error
	// AddAlertSummary starts a summary of an alert and returns its ID.
	AddAlertSummary(ctx context.Context, s api.AlertSummary) (int64, error)
	// FinishAlertSummary records the end of the summary s.ID: status, model, prompt,
	// response, error, sizes, posted and done_at.
	FinishAlertSummary(ctx context.Context, s api.AlertSummary) error
	// ListAlertSummaries lists the summaries of an alert, oldest first.
	ListAlertSummaries(ctx context.Context, alertID int64) ([]api.AlertSummary, error)
	// ListAlertRules lists every alert rule (DESIGN 9.7), by env then kind.
	ListAlertRules(ctx context.Context) ([]api.AlertRule, error)
	// PutAlertRule creates or replaces the rule of r.Env and r.Kind.
	PutAlertRule(ctx context.Context, r api.AlertRule) error
	// DeleteAlertRule removes a rule; ErrNotFound when there is none.
	DeleteAlertRule(ctx context.Context, env, kind string) error
}

// AlertFilter narrows ListAlerts. Zero values mean "any"; BeforeID pages backwards; Text is a
// substring of the text.
type AlertFilter struct {
	Env      api.Env
	Global   bool // only rows without an env
	Severity string
	Status   string
	Text     string
	Since    time.Time
	Until    time.Time
	BeforeID int64
	Limit    int // default and maximum 500
}

// alertText caps what is stored of a text and an error.
func alertText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 { // do not cut a UTF-8 sequence
		n--
	}
	return s[:n]
}
