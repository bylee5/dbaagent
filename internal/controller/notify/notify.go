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
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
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
//
// In Slack it is a colored bar (by severity), a title "[CRITICAL][prod] <Title>" and the body:
// Body when set, else Text. Body is Slack mrkdwn whose values are `chips` (Sprintf makes both);
// Text is the same sentence in plain text, for the alert log and the notification preview.
type Event struct {
	ID       int64
	Env      api.Env
	Host     string // the server it is about ("" none): only for the alert log and its summary
	Subject  string // what it is about, for grouping repeats (DESIGN 9.7): the host, a job, a schedule…
	Severity Severity
	Kind     string // the alert's kind key (DESIGN 9.7), "" none
	Title    string // what happened, in a few words ("" none: the title is the header alone)
	Text     string
	Body     string
}

// verb is a fmt verb, with a unit written right after it (%ds, %dGiB) kept in the same chip.
var verb = regexp.MustCompile(`%[-+# 0]*[0-9]*(?:\.[0-9]+)?[a-zA-Z](?:ms|s|GiB|MiB|GB|MB)?`)

// Sprintf formats an alert twice: text is plain, body puts every value in a chip (Slack inline
// code: dates, versions, results, commands, paths…). A backtick in a value becomes ' so it cannot
// end its chip early; an empty value has no chip. A format that is only "%s" is a sentence made
// elsewhere and is left as it is.
func Sprintf(format string, args ...any) (text, body string) {
	text = fmt.Sprintf(format, args...)
	if format == "%s" {
		return text, text
	}
	clean := make([]any, len(args))
	for i, a := range args {
		clean[i] = a
		switch v := a.(type) {
		case error:
			clean[i] = noTick(v.Error())
		case fmt.Stringer:
			clean[i] = noTick(v.String())
		default:
			if a != nil && reflect.TypeOf(a).Kind() == reflect.String {
				clean[i] = noTick(reflect.ValueOf(a).String())
			}
		}
	}
	chipped := verb.ReplaceAllStringFunc(format, func(m string) string { return "`" + m + "`" })
	body = strings.ReplaceAll(fmt.Sprintf(chipped, clean...), "``", "")
	return text, body
}

// Chip is one value as a Slack chip ("" none).
func Chip(v string) string {
	if v = noTick(v); v == "" {
		return ""
	}
	return "`" + v + "`"
}

func noTick(s string) string { return strings.ReplaceAll(s, "`", "'") }

// Delivery results of an event (the alert log's status, DESIGN 9.6).
const (
	StatusQueued    = "queued"     // waiting to be sent
	StatusSent      = "sent"       // Slack accepted it
	StatusFailed    = "failed"     // every attempt failed
	StatusDropped   = "dropped"    // the queue was full
	StatusNoChannel = "no_channel" // no webhook for the env and no default
	StatusOff       = "off"        // Slack is not configured: recorded only
	StatusMuted     = "muted"      // held back: below the env's minimum severity or the kind is off (DESIGN 9.7)
	StatusGrouped   = "grouped"    // held back: the same alert went out within the grouping time
)

// Result is how the delivery of an event ended. Channel is the webhook's key (prod, default…),
// never its URL. With a bot token, ChannelID and TS locate the posted message (its thread).
type Result struct {
	ID        int64
	Status    string
	Channel   string
	Attempts  int
	Err       string
	At        time.Time
	ChannelID string
	TS        string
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

// Channels maps an env (or "default") to a Slack channel ID, for bot token delivery.
type Channels map[string]string

// CheckChannels validates a channel map: keys default, prod, stg or dev; IDs such as C0123ABC.
func CheckChannels(c Channels) error {
	if len(c) == 0 {
		return errors.New("no channel")
	}
	for k, v := range c {
		if k != "default" && !api.Env(k).Valid() {
			return fmt.Errorf("channel key %q must be default, prod, stg or dev", k)
		}
		if v == "" || len(v) > 32 || strings.Trim(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
			return fmt.Errorf("channel %s: %q is not a channel ID (such as C0123ABCD)", k, v)
		}
	}
	return nil
}

// Bot is bot token delivery (chat.postMessage): unlike incoming webhooks it returns the
// message's ts, so a reply can go to its thread (log-collection.md 10, LA37).
type Bot struct {
	// Token returns the bot token (xoxb-…); it is read on every post, so a new token in the
	// vault takes effect without a restart.
	Token func(ctx context.Context) (string, error)
	// API is the Web API base URL (default https://slack.com/api).
	API string
}

// Slack posts events to incoming webhooks (or with a bot token) from one background
// goroutine, at most one message per MinInterval, retrying failed posts. When the queue is
// full events are dropped and counted, so a Slack outage never slows the controller down.
type Slack struct {
	hooks       Webhooks // webhook URLs, or channel IDs when bot is set
	bot         *Bot
	log         *slog.Logger
	Client      *http.Client
	queue       chan Event
	MinInterval time.Duration
	Retries     int
	dropped     atomic.Int64
	done        chan struct{}
	onResult    atomic.Pointer[func(Result)]
	// Interactive puts the "반복 묶기" list under every alert (Socket Mode). Set it before Run.
	Interactive bool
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

// NewSlackBot creates a notifier that posts with a bot token to the channels.
func NewSlackBot(ch Channels, bot Bot, log *slog.Logger) *Slack {
	if bot.API == "" {
		bot.API = "https://slack.com/api"
	}
	s := NewSlack(Webhooks(ch), log)
	s.bot = &bot
	return s
}

// Threads says whether posted messages have a thread to reply to (bot token delivery).
func (s *Slack) Threads() bool { return s.bot != nil }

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
		ch, attempts, msg, err := s.post(c, e)
		r := Result{ID: e.ID, Status: StatusSent, Channel: ch, Attempts: attempts, ChannelID: msg.Channel, TS: msg.TS}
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

// Header is "[CRITICAL][prod]" ("global" when the event has no env).
func Header(e Event) string {
	env := "global"
	if e.Env != "" {
		env = string(e.Env)
	}
	return fmt.Sprintf("[%s][%s]", strings.ToUpper(string(e.Severity)), env)
}

// Format renders an event as one plain line (its lines joined with " / "), no emoji or images
// (DESIGN 9.6), e.g. "[CRITICAL][prod] agent 연결 끊김: agent 연결이 끊겼습니다. / 서버: db-prod-01".
// It is the notification preview of the Slack message and what the alert summary reads.
func Format(e Event) string {
	text := strings.ReplaceAll(e.Text, "\n", " / ")
	if e.Title != "" {
		return Header(e) + " " + e.Title + ": " + text
	}
	return Header(e) + " " + text
}

// Colors of the Slack bar by severity (the web UI's red, amber and blue).
var Colors = map[Severity]string{Critical: "#B42318", Warning: "#E0A100", Info: "#1F5FBF"}

// Payload is the Slack message of an event: one attachment with the severity's color bar, the
// title and the body (mrkdwn, so chips show as inline code). Still no emoji, icons or images.
func Payload(e Event) map[string]any {
	title := Header(e)
	if e.Title != "" {
		title += " " + e.Title
	}
	body := e.Body
	if body == "" {
		body = e.Text
	}
	color := Colors[e.Severity]
	if color == "" {
		color = Colors[Info]
	}
	return map[string]any{"attachments": []map[string]any{{
		"color": color, "fallback": Format(e), "title": title, "text": body, "mrkdwn_in": []string{"text"},
	}}}
}

// posted locates a message posted with the bot token.
type posted struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// Reply posts text in the thread of a message posted with the bot token (channel ID and ts
// from Result), retrying like events. Text is mrkdwn without emoji or images (DESIGN 9.6).
func (s *Slack) Reply(ctx context.Context, channel, ts, text string) error {
	if s.bot == nil {
		return errors.New("replies need bot token delivery (slack.bot_channels)")
	}
	_, err := s.retry(ctx, func() (posted, bool, error) {
		return s.botPost(ctx, map[string]any{"channel": channel, "thread_ts": ts, "text": text})
	})
	return err
}

// retry runs one post up to 1+Retries times; f says whether its error is worth retrying.
func (s *Slack) retry(ctx context.Context, f func() (posted, bool, error)) (attempts int, err error) {
	for attempt := 0; attempt <= s.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			case <-ctx.Done():
				return attempts, ctx.Err()
			}
		}
		attempts++
		var again bool
		if _, again, err = f(); err == nil || !again {
			return attempts, err
		}
	}
	return attempts, err
}

// botPost calls chat.postMessage once: the message, whether a failure may pass on retry.
func (s *Slack) botPost(ctx context.Context, msg map[string]any) (posted, bool, error) {
	tok, err := s.bot.Token(ctx)
	if err != nil {
		return posted{}, false, fmt.Errorf("bot token: %w", err)
	}
	body, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.bot.API, "/")+"/chat.postMessage", bytes.NewReader(body))
	if err != nil {
		return posted{}, false, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := s.Client.Do(req)
	if err != nil {
		return posted{}, true, errors.New(strings.ReplaceAll(err.Error(), tok, "<token>"))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 {
		return posted{}, true, fmt.Errorf("slack answered %d", resp.StatusCode)
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		// missing_scope names the scope the call needs and the ones the token has
		Needed   string `json:"needed"`
		Provided string `json:"provided"`
		posted
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return posted{}, true, fmt.Errorf("slack answered %d: %w", resp.StatusCode, err)
	}
	if !out.OK {
		// ratelimited and Slack's own failures may pass; a bad token or channel will not
		again := out.Error == "ratelimited" || out.Error == "internal_error" || out.Error == "fatal_error" || out.Error == "service_unavailable"
		if out.Needed != "" {
			return posted{}, again, fmt.Errorf("slack: %s (needed %s, token has %s)", out.Error, out.Needed, out.Provided)
		}
		return posted{}, again, fmt.Errorf("slack: %s", out.Error)
	}
	return out.posted, false, nil
}

func (s *Slack) payload(e Event) map[string]any {
	if s.Interactive {
		return InteractivePayload(e)
	}
	return Payload(e)
}

// post sends e: the channel key it went to ("" none), the attempts made and, with a bot
// token, the posted message.
func (s *Slack) post(ctx context.Context, e Event) (channel string, attempts int, msg posted, err error) {
	key, u := s.hook(e.Env)
	if u == "" {
		return "", 0, msg, nil // no channel for this env and no default
	}
	if s.bot != nil {
		attempts, err = s.retry(ctx, func() (posted, bool, error) {
			m := s.payload(e)
			m["channel"] = u
			p, again, err := s.botPost(ctx, m)
			msg = p
			return p, again, err
		})
		return key, attempts, msg, err
	}
	body, _ := json.Marshal(s.payload(e))
	for attempt := 0; attempt <= s.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			case <-ctx.Done():
				return key, attempts, msg, ctx.Err()
			}
		}
		attempts++
		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			return key, attempts, msg, err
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
			return key, attempts, msg, nil
		}
		err = fmt.Errorf("slack answered %d", resp.StatusCode)
		if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests {
			return key, attempts, msg, err // bad webhook or payload: retrying will not help
		}
	}
	return key, attempts, msg, err
}
