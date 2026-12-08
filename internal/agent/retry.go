package agent

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"
)

// backoff grows exponentially up to max and adds jitter, so that agents cut off together
// do not all reconnect in the same second when the controller comes back.
type backoff struct {
	base, max, cur time.Duration
}

func newBackoff(base, max time.Duration) *backoff { return &backoff{base: base, max: max} }

// next returns the delay before the next attempt: uniform in [cur/2, cur].
func (b *backoff) next() time.Duration {
	if b.cur == 0 {
		b.cur = b.base
	} else {
		b.cur = min(b.cur*2, b.max)
	}
	half := b.cur / 2
	return half + rand.N(b.cur-half+1)
}

func (b *backoff) reset() { b.cur = 0 }

// sleep waits d or until ctx ends; it reports whether ctx is still alive.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// outage turns a stream of controller-call failures into few log lines: the first failure,
// then one summary every interval while it lasts, and one line when the controller answers again.
// Without it an unreachable controller produced a WARN per heartbeat and per poll forever.
type outage struct {
	log      *slog.Logger
	interval time.Duration

	// onState is told after every controller call whether it succeeded (metrics).
	onState func(ok bool)

	mu       sync.Mutex
	since    time.Time // zero while healthy
	lastLog  time.Time
	failures int
}

func newOutage(log *slog.Logger, interval time.Duration) *outage {
	return &outage{log: log, interval: interval}
}

func (o *outage) fail(op string, err error) {
	if o.onState != nil {
		o.onState(false)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	o.failures++
	switch {
	case o.since.IsZero():
		o.since, o.lastLog = now, now
		o.log.Warn("controller unreachable", "op", op, "err", err)
	case now.Sub(o.lastLog) >= o.interval:
		o.lastLog = now
		o.log.Warn("controller still unreachable", "op", op, "err", err,
			"for", now.Sub(o.since).Round(time.Second).String(), "failures", o.failures)
	}
}

func (o *outage) ok() {
	if o.onState != nil {
		o.onState(true)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.since.IsZero() {
		return
	}
	o.log.Info("controller reachable again",
		"after", time.Since(o.since).Round(time.Second).String(), "failures", o.failures)
	o.since, o.failures = time.Time{}, 0
}
