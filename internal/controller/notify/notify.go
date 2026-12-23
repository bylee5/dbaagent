// Package notify sends controller events to Slack (DESIGN 9.3, 3.6). Metric alerts go through
// Alertmanager; this covers what only the controller knows: job failures, halted rollouts,
// secret reads, offline agents.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/bylee5/dbaagent/internal/api"
)

// Severity of an event.
type Severity string

const (
	Info     Severity = "info"
	Warning  Severity = "warning"
	Critical Severity = "critical"
)

// Event is one notification. Env "" goes to the default channel. ID is the alert log row
// (0: not recorded); the result of its delivery is reported with it.
type Event struct {
	ID       int64
	Env      api.Env
	Severity Severity
	Text     string
}

// Delivery results of an event (the alert log's status, DESIGN 9.6).
const (
	StatusQueued    = "queued"     // waiting to be sent
	StatusSent      = "sent"       // Slack accepted it
	StatusFailed    = "failed"     // every attempt failed
	StatusDropped   = "dropped"    // the queue was full
	StatusNoChannel = "no_channel" // no webhook for the env and no default
	StatusOff       = "off"        // Slack is not configured: recorded only
)

// Result is how the delivery of an event ended. Channel is the webhook's key (prod, default…),
// never its URL.
type Result struct {
	ID       int64
	Status   string
	Channel  string
	Attempts int
	Err      string
	At       time.Time
}

// Notifier delivers events. Notify must not block.
type Notifier interface {
	Notify(Event)
}

// Nop discards events (Slack not configured).
type Nop struct{}

func (Nop) Notify(Event) {}

// Webhooks maps an env (or "default") to a Slack incoming webhook URL.
type Webhooks map[string]string

// LoadWebhooks reads a YAML file such as
//
//	default: https://hooks.slack.com/services/...
//	prod:    https://hooks.slack.com/services/...
//
// The URLs are credentials: the file must not be readable by others.
func LoadWebhooks(path string) (Webhooks, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var w Webhooks
	if err := yaml.Unmarshal(b, &w); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for k, v := range w {
		if k != "default" && !api.Env(k).Valid() {
			return nil, fmt.Errorf("%s: key %q must be default, prod, stg or dev", path, k)
		}
		u, err := url.Parse(v)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("%s: %s must be an https URL", path, k)
		}
	}
	if len(w) == 0 {
		return nil, fmt.Errorf("%s: no webhook", path)
	}
	return w, nil
}

// Slack posts events to incoming webhooks from one background goroutine, at most one
// message per MinInterval, retrying failed posts. When the queue is full events are
// dropped and counted, so a Slack outage never slows the controller down.
type Slack struct {
	hooks       Webhooks
	log         *slog.Logger
	Client      *http.Client
	queue       chan Event
	MinInterval time.Duration
	Retries     int
	dropped     atomic.Int64
	done        chan struct{}
	onResult    atomic.Pointer[func(Result)]
}

// SetOnResult reports how each event's delivery ended (the controller records it).
func (s *Slack) SetOnResult(f func(Result)) { s.onResult.Store(&f) }

func (s *Slack) report(r Result) {
	if f := s.onResult.Load(); f != nil && r.ID != 0 {
		r.At = time.Now()
		(*f)(r)
	}
}

// NewSlack creates the notifier; call Run to start delivery.
func NewSlack(hooks Webhooks, log *slog.Logger) *Slack {
	return &Slack{
		hooks: hooks, log: log,
		Client:      &http.Client{Timeout: 10 * time.Second},
		queue:       make(chan Event, 1000),
		MinInterval: time.Second,
		Retries:     3,
		done:        make(chan struct{}),
	}
}

func (s *Slack) Notify(e Event) {
	select {
	case s.queue <- e:
	default:
		if n := s.dropped.Add(1); n == 1 || n%100 == 0 {
			s.log.Warn("slack queue full; notifications dropped", "dropped", n)
		}
		s.report(Result{ID: e.ID, Status: StatusDropped, Err: "queue full"})
	}
}

// Run delivers queued events until ctx ends, then flushes what is queued for up to 5s.
func (s *Slack) Run(ctx context.Context) {
	defer close(s.done)
	var last time.Time
	send := func(c context.Context, e Event) {
		if wait := s.MinInterval - time.Since(last); wait > 0 {
			select {
			case <-time.After(wait):
			case <-c.Done():
				return
			}
		}
		last = time.Now()
		ch, attempts, err := s.post(c, e)
		r := Result{ID: e.ID, Status: StatusSent, Channel: ch, Attempts: attempts}
		switch {
		case err != nil:
			r.Status, r.Err = StatusFailed, err.Error()
			s.log.Error("slack notification failed", "env", e.Env, "err", err, "text", e.Text)
		case ch == "":
			r.Status = StatusNoChannel
		default:
			s.log.Info("slack notification sent", "env", e.Env, "severity", e.Severity, "channel", ch, "id", e.ID)
		}
		s.report(r)
	}
	for {
		select {
		case e := <-s.queue:
			// shutdown does not abandon an event being sent (it may be waiting to retry):
			// like the queued ones it gets a bounded time to go out
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			send(c, e)
			cancel()
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for {
				select {
				case e := <-s.queue:
					send(fctx, e)
				default:
					return
				}
			}
		}
	}
}

// Done is closed when Run has returned.
func (s *Slack) Done() <-chan struct{} { return s.done }

// hook is the webhook of env and its key ("" none).
func (s *Slack) hook(env api.Env) (key, u string) {
	if u, ok := s.hooks[string(env)]; ok && env != "" {
		return string(env), u
	}
	if u, ok := s.hooks["default"]; ok {
		return "default", u
	}
	return "", ""
}

// Format renders an event as Slack text: plain text only, no emoji or images
// (DESIGN 9.6), e.g. "[CRITICAL][prod] agent db-prod-01 is offline".
func Format(e Event) string {
	env := "global"
	if e.Env != "" {
		env = string(e.Env)
	}
	return fmt.Sprintf("[%s][%s] %s", strings.ToUpper(string(e.Severity)), env, e.Text)
}

// post sends e: the channel key it went to ("" none) and the attempts made.
func (s *Slack) post(ctx context.Context, e Event) (channel string, attempts int, err error) {
	key, u := s.hook(e.Env)
	if u == "" {
		return "", 0, nil // no channel for this env and no default
	}
	body, _ := json.Marshal(map[string]string{"text": Format(e)})
	for attempt := 0; attempt <= s.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			case <-ctx.Done():
				return key, attempts, ctx.Err()
			}
		}
		attempts++
		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			return key, attempts, err
		}
		req.Header.Set("Content-Type", "application/json")
		var resp *http.Response
		resp, err = s.Client.Do(req)
		if err != nil {
			err = errors.New(strings.ReplaceAll(err.Error(), u, "<webhook>")) // the URL is a credential
			continue
		}
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			return key, attempts, nil
		}
		err = fmt.Errorf("slack answered %d", resp.StatusCode)
		if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests {
			return key, attempts, err // bad webhook or payload: retrying will not help
		}
	}
	return key, attempts, err
}
