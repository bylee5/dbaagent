package logship

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// Batch limits (docs/log-collection.md 4.2 step 3).
const (
	batchRows  = 1000
	batchBytes = 4 << 20
	batchEvery = 5 * time.Second
	idleFlush  = 5 * time.Second // the last record ends after 5 s without a following line
)

// shipper is what every local source shares: rows from records, per-table batches, sending with
// retries, the source's state and its metrics.
type shipper struct {
	name    string
	parser  logparse.Parser
	sink    func() Sink
	met     *metrics
	log     *slog.Logger
	now     func() time.Time
	limit   int       // rows per second
	cutoff  time.Time // backfill: rows older than this are dropped
	batches map[string]*logparse.Batch
	newest  time.Time // newest row time in the open batches
	opened  time.Time // when the oldest open batch got its first row
	rate    struct {
		sec  int64
		rows int
	}

	mu sync.Mutex
	st api.LogSourceStatus
}

func newShipper(name string, p logparse.Parser, sink func() Sink, met *metrics, log *slog.Logger, now func() time.Time, limit int) *shipper {
	return &shipper{name: name, parser: p, sink: sink, met: met, log: log.With("log_source", name), now: now, limit: limit,
		batches: map[string]*logparse.Batch{}, st: api.LogSourceStatus{Source: name, State: api.LogStateWaiting}}
}

func (s *shipper) status() api.LogSourceStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	if st.LastSentAt != nil {
		t := *st.LastSentAt
		st.LastSentAt = &t
	}
	return st
}

func (s *shipper) setState(state, errText string) {
	s.mu.Lock()
	s.st.State, s.st.Error = state, errText
	s.mu.Unlock()
}

func (s *shipper) setFile(path string) {
	s.mu.Lock()
	s.st.File = path
	s.mu.Unlock()
}

func (s *shipper) addGap() {
	s.mu.Lock()
	s.st.Gaps++
	s.mu.Unlock()
	s.met.gaps.WithLabelValues(s.name).Inc()
}

// caughtUp marks the source as having nothing waiting: no lag.
func (s *shipper) caughtUp() {
	s.mu.Lock()
	if s.st.State == api.LogStateOK {
		s.st.LagSec = 0
	}
	s.mu.Unlock()
	s.met.lag.WithLabelValues(s.name).Set(0)
}

// add parses one record into the open batches. It reports whether the batches are full.
func (s *shipper) add(ctx context.Context, rec logparse.Record) bool {
	rows, ok := s.parser.Parse(rec)
	if !ok {
		s.met.lines.WithLabelValues(s.name, "parse_failed").Inc()
	}
	return s.addRows(ctx, rows)
}

// addRows puts rows made elsewhere (binlog and oplog summaries) into the open batches. It reports
// whether the batches are full.
func (s *shipper) addRows(ctx context.Context, rows []logparse.Row) bool {
	for _, r := range rows {
		m := r.Base()
		if !s.cutoff.IsZero() && m.TS.Before(s.cutoff) {
			continue
		}
		s.throttle(ctx)
		b := s.batches[r.Table()]
		if b == nil {
			b = logparse.NewBatch(r.Table())
			s.batches[r.Table()] = b
			if s.opened.IsZero() {
				s.opened = s.now()
			}
		}
		if err := b.Add(r); err != nil {
			s.log.Warn("log row dropped", "err", err)
			continue
		}
		if m.TS.After(s.newest) {
			s.newest = m.TS.Time
		}
		if rowTruncated(r) {
			s.met.lines.WithLabelValues(s.name, "truncated").Inc()
		}
	}
	return s.full()
}

func rowTruncated(r logparse.Row) bool {
	switch x := r.(type) {
	case *logparse.LogRow:
		return x.Truncated
	case *logparse.SlowRow:
		return x.Truncated
	case *logparse.QueryRow:
		return x.Truncated
	case *logparse.ChangeRow:
		return x.Truncated
	}
	return false
}

// throttle keeps the source under its rows per second (4.5): it reads later, it drops nothing.
func (s *shipper) throttle(ctx context.Context) {
	if s.limit <= 0 {
		return
	}
	now := s.now()
	if sec := now.Unix(); sec != s.rate.sec {
		s.rate.sec, s.rate.rows = sec, 0
	}
	s.rate.rows++
	if s.rate.rows > s.limit {
		wait := time.Until(time.Unix(s.rate.sec+1, 0))
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		s.rate.sec, s.rate.rows = s.now().Unix(), 1
	}
}

func (s *shipper) full() bool {
	for _, b := range s.batches {
		if b.Rows >= batchRows || b.Raw >= batchBytes {
			return true
		}
	}
	return false
}

// due says whether the open batches have waited long enough.
func (s *shipper) due() bool { return !s.opened.IsZero() && s.now().Sub(s.opened) >= batchEvery }

// pending says whether rows wait to be sent.
func (s *shipper) pending() bool { return len(s.batches) > 0 }

// flush sends every open batch, retrying until each is in ClickHouse (4.4); only then may the
// caller save its position (LA5). It returns ctx.Err() if the agent stops meanwhile.
func (s *shipper) flush(ctx context.Context) error {
	if len(s.batches) == 0 {
		return nil
	}
	for _, table := range []string{logparse.TableLogs, logparse.TableSlow, logparse.TableQuery, logparse.TableChange} {
		b := s.batches[table]
		if b == nil {
			continue
		}
		if err := s.send(ctx, b); err != nil {
			return err
		}
		delete(s.batches, table)
		s.met.lines.WithLabelValues(s.name, "sent").Add(float64(b.Rows))
		s.mu.Lock()
		s.st.Lines += int64(b.Rows)
		s.mu.Unlock()
	}
	now := s.now()
	lag := now.Sub(s.newest).Seconds()
	if lag < 0 {
		lag = 0
	}
	s.mu.Lock()
	t := s.newest
	s.st.LastSentAt, s.st.LagSec = &t, lag
	s.st.State, s.st.Error = api.LogStateOK, ""
	s.mu.Unlock()
	s.met.lag.WithLabelValues(s.name).Set(lag)
	s.opened, s.newest = time.Time{}, time.Time{}
	return nil
}

// permanentWait is how long a source stopped by a 4xx waits before it tries the batch again, in
// case someone fixed the cause (schema, password, policy).
const permanentWait = 10 * time.Minute

func (s *shipper) send(ctx context.Context, b *logparse.Batch) error {
	body := b.Bytes()
	if len(body) > api.LogMaxBatch {
		// cannot happen with batchBytes of raw text, but never send what the relay refuses
		s.log.Error("log batch over the limit dropped", "table", b.Table, "bytes", len(body), "rows", b.Rows)
		s.met.lines.WithLabelValues(s.name, "dropped_oversize").Add(float64(b.Rows))
		return nil
	}
	wait := time.Second
	for {
		err := s.sink().Send(ctx, b.Table, body)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var se *SendError
		code, perm, after := "other", false, time.Duration(0)
		if errors.As(err, &se) {
			code, perm, after = se.Code, se.Permanent, se.RetryAfter
		}
		s.met.sendErrors.WithLabelValues(s.name, code).Inc()
		d := wait
		state := api.LogStateFailing
		if perm {
			state, d = api.LogStateStopped, permanentWait
		} else if after > 0 {
			d = after
		}
		s.setState(state, err.Error())
		s.log.Warn("log send failed", "table", b.Table, "rows", b.Rows, "retry_in", d, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
		wait = min(wait*2, time.Minute)
	}
}
