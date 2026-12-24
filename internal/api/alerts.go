package api

import "time"

// AlertRecord is one notification the controller sent or tried to send to Slack (the alert
// log, DESIGN 9.6). Status is queued, sent, failed, dropped, no_channel or off (Slack not
// configured); Channel is the webhook's key (prod, stg, dev, default), never its URL.
type AlertRecord struct {
	ID       int64      `json:"id"`
	At       time.Time  `json:"at"`
	Env      Env        `json:"env,omitempty"`  // "" global
	Host     string     `json:"host,omitempty"` // the server it is about ("" none): its summary reads this host's logs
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
