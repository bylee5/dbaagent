package logship

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
)

// Sink sends one gzip JSONEachRow batch of one table (docs/log-collection.md 4.4). It returns only
// after ClickHouse has the rows.
type Sink interface {
	Send(ctx context.Context, table string, gz []byte) error
	Kind() string
}

// SendError says how to treat a failed send.
type SendError struct {
	Permanent  bool          // a 4xx: retrying the same batch cannot help (4.4)
	RetryAfter time.Duration // the relay's Retry-After
	Code       string        // for dba_log_send_errors_total
	Err        error
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

// RelayClient is the part of the controller client the relay sink uses.
type RelayClient interface {
	PostLogs(ctx context.Context, table string, gz []byte) error
}

// RelaySink sends through the controller's log relay (5.5).
type RelaySink struct{ C RelayClient }

func (RelaySink) Kind() string { return api.LogSinkRelay }

func (s RelaySink) Send(ctx context.Context, table string, gz []byte) error {
	err := s.C.PostLogs(ctx, table, gz)
	if err == nil {
		return nil
	}
	var se *client.StatusError
	if errors.As(err, &se) {
		perm := se.Code/100 == 4 && se.Code != http.StatusRequestTimeout && se.Code != http.StatusTooManyRequests
		return &SendError{Permanent: perm, RetryAfter: se.RetryAfter, Code: fmt.Sprint(se.Code), Err: err}
	}
	if errors.Is(err, client.ErrUnauthorized) {
		return &SendError{Code: "401", Err: err} // the agent re-enrolls; keep the batch
	}
	return &SendError{Code: "net", Err: err}
}

// DirectSink inserts into ClickHouse itself (direct, 4.4).
type DirectSink struct {
	CH       *clickhouse.Client
	Database string
}

func (DirectSink) Kind() string { return api.LogSinkDirect }

func (s DirectSink) Send(ctx context.Context, table string, gz []byte) error {
	err := s.CH.Insert(ctx, s.Database, table, gz)
	if err == nil {
		return nil
	}
	var ce *clickhouse.Error
	if errors.As(err, &ce) {
		return &SendError{Permanent: ce.Permanent(), Code: fmt.Sprint(ce.Status), Err: err}
	}
	return &SendError{Code: "net", Err: err}
}

// noSink is the sink of a plan the agent cannot send with yet (direct without a password).
type noSink struct{ why string }

func (noSink) Kind() string { return "none" }
func (s noSink) Send(context.Context, string, []byte) error {
	return &SendError{RetryAfter: time.Minute, Code: "nosink", Err: errors.New(s.why)}
}
