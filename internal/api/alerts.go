package api

import (
	"fmt"
	"time"
)

// AlertRecord is one notification the controller sent or tried to send to Slack (the alert
// log, DESIGN 9.6). Status is queued, sent, failed, dropped, no_channel, off (Slack not
// configured), muted or grouped (held back by the alert rules, DESIGN 9.7); Channel is the
// webhook's key (prod, stg, dev, default), never its URL. Kind is the alert's kind key.
type AlertRecord struct {
	ID       int64      `json:"id"`
	At       time.Time  `json:"at"`
	Env      Env        `json:"env,omitempty"`  // "" global
	Host     string     `json:"host,omitempty"` // the server it is about ("" none): its summary reads this host's logs
	Kind     string     `json:"kind,omitempty"` // the kind key (DESIGN 9.7)
	Severity string     `json:"severity"`       // info, warning, critical
	Text     string     `json:"text"`
	Status   string     `json:"status"`
	Channel  string     `json:"channel,omitempty"`
	Attempts int        `json:"attempts"`
	Error    string     `json:"error,omitempty"`
	DoneAt   *time.Time `json:"done_at,omitempty"` // when the delivery ended
	// SlackChannel and SlackTS locate the posted message (bot token delivery only): the
	// summary is replied in its thread (log-collection.md 10).
	SlackChannel string `json:"slack_channel,omitempty"`
	SlackTS      string `json:"slack_ts,omitempty"`
}

// AlertSummary is the model's summary of an alert (log-collection.md 10, step L5): the prompt
// sent and the answer, kept with the alert log row. Status is running, done, failed, refused
// or skipped; Posted says whether it went to the alert's Slack thread.
type AlertSummary struct {
	ID           int64      `json:"id"`
	AlertID      int64      `json:"alert_id"`
	At           time.Time  `json:"at"`
	Env          Env        `json:"env,omitempty"`
	Host         string     `json:"host"`
	Status       string     `json:"status"`
	Model        string     `json:"model,omitempty"`
	Prompt       string     `json:"prompt,omitempty"`
	Response     string     `json:"response,omitempty"`
	Error        string     `json:"error,omitempty"`
	InputBytes   int        `json:"input_bytes"`
	InputTokens  int64      `json:"input_tokens"`
	OutputTokens int64      `json:"output_tokens"`
	Posted       bool       `json:"posted"`
	DoneAt       *time.Time `json:"done_at,omitempty"`
}

// Alert summary statuses.
const (
	SummaryRunning = "running"
	SummaryDone    = "done"
	SummaryFailed  = "failed"
	SummaryRefused = "refused" // the model declined
)

// AlertKeepDays is how long the alert log keeps a row.
const AlertKeepDays = 90

// AlertRule decides whether the controller's alerts of one kind in one env go to Slack, and how
// often (DESIGN 9.7). Env is prod, stg, dev or global (alerts without an env); Kind is a kind
// key or "*", the env's default. RepeatSec nil follows "*" (then 30 minutes); 0 does not group.
// MinSeverity is only for "*": alerts below it are not sent ("" info).
type AlertRule struct {
	Env         string    `json:"env"`
	Kind        string    `json:"kind"`
	Enabled     bool      `json:"enabled"`
	RepeatSec   *int      `json:"repeat_sec"`
	MinSeverity string    `json:"min_severity,omitempty"`
	UpdatedBy   string    `json:"updated_by,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// AlertKind is one kind of controller alert as the API lists it (DESIGN 9.7).
type AlertKind struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	Severity string `json:"severity"`
}

// Alert rule limits and defaults.
const (
	AlertRuleGlobal       = "global"            // the env of alerts without one
	AlertRuleDefault      = "*"                 // the kind of an env's default rule
	AlertRepeatDefault    = 30 * time.Minute    // grouping when no rule says otherwise
	AlertRepeatMax        = 30 * 24 * time.Hour // the longest grouping
	AlertRepeatMinNonZero = time.Minute
)

// AlertRuleEnv is the rule env of an alert's env ("" is global).
func AlertRuleEnv(e Env) string {
	if e == "" {
		return AlertRuleGlobal
	}
	return string(e)
}

// Check validates a rule; known says whether a kind key exists.
func (r AlertRule) Check(known func(string) bool) error {
	if r.Env != AlertRuleGlobal && !Env(r.Env).Valid() {
		return fmt.Errorf("env %q: prod, stg, dev or global", r.Env)
	}
	if r.Kind != AlertRuleDefault && !known(r.Kind) {
		return fmt.Errorf("unknown alert kind %q (dbactl alert kinds)", r.Kind)
	}
	if r.RepeatSec != nil {
		d := time.Duration(*r.RepeatSec) * time.Second
		if *r.RepeatSec < 0 || (d > 0 && d < AlertRepeatMinNonZero) || d > AlertRepeatMax {
			return fmt.Errorf("repeat %v: 0 (no grouping) or 1m to 30d", d)
		}
	}
	switch r.MinSeverity {
	case "", "info", "warning", "critical":
	default:
		return fmt.Errorf("min severity %q: info, warning or critical", r.MinSeverity)
	}
	if r.MinSeverity != "" && r.Kind != AlertRuleDefault {
		return fmt.Errorf("min severity is set on the env's default rule (kind *), not on %s", r.Kind)
	}
	return nil
}
