package api

import "time"

// AlertRecord is one notification the controller sent or tried to send to Slack (the alert
// log, DESIGN 9.6). Status is queued, sent, failed, dropped, no_channel or off (Slack not
// configured); Channel is the webhook's key (prod, stg, dev, default), never its URL.
type AlertRecord struct {
	ID       int64      `json:"id"`
	At       time.Time  `json:"at"`
	Env      Env        `json:"env,omitempty"` // "" global
	Severity string     `json:"severity"`      // info, warning, critical
	Text     string     `json:"text"`
	Status   string     `json:"status"`
	Channel  string     `json:"channel,omitempty"`
	Attempts int        `json:"attempts"`
	Error    string     `json:"error,omitempty"`
	DoneAt   *time.Time `json:"done_at,omitempty"` // when the delivery ended
}

// AlertKeepDays is how long the alert log keeps a row.
const AlertKeepDays = 90
