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
	// PurgeAlerts deletes the rows older than before and returns how many.
	PurgeAlerts(ctx context.Context, before time.Time) (int, error)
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
