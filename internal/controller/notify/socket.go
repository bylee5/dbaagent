package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Slack Socket Mode (DESIGN 9.7): the controller dials out to Slack and receives what people
// choose in the list under an alert. No inbound port is needed.

// ruleAction is the action_id of the list; its block_id is "alert_rule|<env>|<kind>|<alert ID>".
const ruleAction = "alert_rule"

// ChoiceOff is the choice "이 종류 끄기"; the others are seconds.
const ChoiceOff = "off"

// RepeatChoices are the grouping times the list offers, with their labels.
var RepeatChoices = []struct {
	D     time.Duration
	Label string
}{{30 * time.Minute, "30분"}, {6 * time.Hour, "6시간"}, {24 * time.Hour, "1일"}, {7 * 24 * time.Hour, "1주일"}}

// Choice is one choice made in the list under an alert.
type Choice struct {
	Env     string // prod, stg, dev or global
	Kind    string
	AlertID int64 // the alert log row (0: it was not recorded)
	Off     bool  // turn the kind off
	Repeat  time.Duration
	UserID  string // Slack user ID
	User    string // Slack user name, for people to read
}

// sectionMax is Slack's limit for a section's text (3000), with room to spare.
const sectionMax = 2900

// InteractivePayload is Payload with the list under the alert (Socket Mode). The bar and the
// notification preview stay; title and body become blocks, as a list can only sit in blocks.
// An event without a kind has no rule to change and keeps the plain form.
func InteractivePayload(e Event) map[string]any {
	m := Payload(e)
	if e.Kind == "" {
		return m
	}
	att := m["attachments"].([]map[string]any)[0]
	text := "*" + att["title"].(string) + "*\n" + att["text"].(string)
	var blocks []map[string]any
	for _, t := range sections(text) {
		blocks = append(blocks, map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": t}})
	}
	option := func(label, value string) map[string]any {
		return map[string]any{"text": map[string]any{"type": "plain_text", "text": label, "emoji": false}, "value": value}
	}
	var opts []map[string]any
	for _, c := range RepeatChoices {
		opts = append(opts, option("반복 묶기 "+c.Label, strconv.Itoa(int(c.D/time.Second))))
	}
	opts = append(opts, option("이 종류 끄기 ("+api.AlertRuleEnv(e.Env)+")", ChoiceOff))
	blocks = append(blocks, map[string]any{
		"type": "actions", "block_id": fmt.Sprintf("%s|%s|%s|%d", ruleAction, api.AlertRuleEnv(e.Env), e.Kind, e.ID),
		"elements": []map[string]any{{"type": "static_select", "action_id": ruleAction,
			"placeholder": map[string]any{"type": "plain_text", "text": "반복 묶기", "emoji": false}, "options": opts}},
	})
	return map[string]any{"attachments": []map[string]any{{"color": att["color"], "fallback": att["fallback"], "blocks": blocks}}}
}

// sections splits text at line ends into parts a section can hold; a longer line is cut.
func sections(text string) []string {
	var out []string
	cur := ""
	for _, l := range strings.Split(text, "\n") {
		if r := []rune(l); len(r) > sectionMax {
			l = string(r[:sectionMax-1]) + "…"
		}
		if cur != "" && len([]rune(cur))+1+len([]rune(l)) > sectionMax {
			out, cur = append(out, cur), ""
		}
		if cur != "" {
			cur += "\n"
		}
		cur += l
	}
	return append(out, cur)
}

// Socket receives choices over Socket Mode and answers them.
type Socket struct {
	// Token returns the app-level token (xapp-…, scope connections:write); it is read on every
	// connection, so a new token in the vault takes effect without a restart.
	Token func(ctx context.Context) (string, error)
	// On applies a choice and returns the reply (Slack mrkdwn), "" for none.
	On func(ctx context.Context, c Choice) string
	// Slack sends the replies: in the thread with a bot token, else to the response URL.
	Slack *Slack
	Log   *slog.Logger
	// API is the Web API base URL (default https://slack.com/api).
	API string

	TLS   *tls.Config                           // tests
	Proxy func(*http.Request) (*url.URL, error) // default http.ProxyFromEnvironment

	retryMin, retryMax time.Duration // tests
	hooksURL           string        // tests: the response URLs' prefix
}

type interaction struct {
	Type string `json:"type"`
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
	Container struct {
		MessageTS string `json:"message_ts"`
		ChannelID string `json:"channel_id"`
	} `json:"container"`
	ResponseURL string `json:"response_url"`
	Actions     []struct {
		ActionID string `json:"action_id"`
		BlockID  string `json:"block_id"`
		Value    string `json:"value"` // where Slack's reference puts a choice; it sends selected_option
		Selected struct {
			Value string `json:"value"`
		} `json:"selected_option"`
	} `json:"actions"`
}

// Run keeps a connection open until ctx ends. An error is logged when it changes, not on every
// attempt: a missing token or a sealed vault may last for hours.
func (k *Socket) Run(ctx context.Context) {
	if k.API == "" {
		k.API = "https://slack.com/api"
	}
	if k.Proxy == nil {
		k.Proxy = http.ProxyFromEnvironment
	}
	if k.retryMin == 0 {
		k.retryMin, k.retryMax = time.Second, time.Minute
	}
	if k.hooksURL == "" {
		k.hooksURL = "https://hooks.slack.com/"
	}
	// one worker applies the choices in order, so a slow reply never delays an ack
	work := make(chan interaction, 100)
	go func() {
		for {
			select {
			case in := <-work:
				k.handle(ctx, in)
			case <-ctx.Done():
				return
			}
		}
	}()
	wait, last := k.retryMin, ""
	for ctx.Err() == nil {
		start := time.Now()
		hello, err := k.session(ctx, work)
		if ctx.Err() != nil {
			return
		}
		if hello {
			last = ""
		}
		stable := hello && time.Since(start) >= k.retryMax // else a link that drops at once backs off too
		if stable {
			wait = k.retryMin
		}
		if err != nil && err.Error() != last {
			last = err.Error()
			k.Log.Warn("slack socket mode: not connected; retrying", "err", err)
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		if !stable {
			wait = min(wait*2, k.retryMax)
		}
	}
}

// session is one connection: hello says it was up; a nil error is Slack asking to reconnect.
func (k *Socket) session(ctx context.Context, work chan<- interaction) (hello bool, err error) {
	u, err := k.open(ctx)
	if err != nil {
		return false, err
	}
	ws, err := dialWS(ctx, u, k.TLS, k.Proxy)
	if err != nil {
		return false, err
	}
	go ws.keepAlive(ctx)
	defer ws.Close()
	for {
		b, err := ws.ReadText()
		if err != nil {
			return hello, err
		}
		var env struct {
			Type       string          `json:"type"`
			Reason     string          `json:"reason"`
			EnvelopeID string          `json:"envelope_id"`
			Payload    json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(b, &env) != nil {
			continue
		}
		if env.EnvelopeID != "" { // within 3s, whatever it is
			ack, _ := json.Marshal(map[string]string{"envelope_id": env.EnvelopeID})
			if err := ws.WriteText(ack); err != nil {
				return hello, err
			}
		}
		switch env.Type {
		case "hello":
			hello = true
			k.Log.Info("slack socket mode connected")
		case "disconnect":
			if env.Reason == "link_disabled" {
				return false, errors.New("Socket Mode is turned off in the Slack app")
			}
			return hello, nil
		case "interactive":
			var in interaction
			if json.Unmarshal(env.Payload, &in) != nil {
				continue
			}
			select {
			case work <- in:
			default:
				k.Log.Warn("slack socket mode: too many choices waiting; one dropped", "user", in.User.ID)
			}
		}
	}
}

// open asks for a connection URL (apps.connections.open).
func (k *Socket) open(ctx context.Context) (string, error) {
	tok, err := k.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("app-level token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(k.API, "/")+"/apps.connections.open", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := k.Slack.Client.Do(req)
	if err != nil {
		return "", errors.New(strings.ReplaceAll(err.Error(), tok, "<token>"))
	}
	defer resp.Body.Close()
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		URL   string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("apps.connections.open answered %d", resp.StatusCode)
	}
	if !out.OK {
		return "", fmt.Errorf("apps.connections.open: %s", out.Error)
	}
	return out.URL, nil
}

var slackUserID = regexp.MustCompile(`^[UW][A-Z0-9]{1,30}$`)

// choice reads the list's choice; false for anything else the app may receive.
func (in interaction) choice() (Choice, bool) {
	if in.Type != "block_actions" || len(in.Actions) != 1 || in.Actions[0].ActionID != ruleAction || !slackUserID.MatchString(in.User.ID) {
		return Choice{}, false
	}
	a := in.Actions[0]
	p := strings.Split(a.BlockID, "|")
	if len(p) != 4 || p[0] != ruleAction {
		return Choice{}, false
	}
	c := Choice{Env: p[1], Kind: p[2], UserID: in.User.ID, User: in.User.Username}
	if c.User == "" {
		c.User = in.User.Name
	}
	if c.User == "" {
		c.User = c.UserID
	}
	c.User = strings.NewReplacer("<", "", ">", "", "&", "").Replace(c.User) // Slack's control characters
	if r := []rune(c.User); len(r) > 80 {
		c.User = string(r[:80])
	}
	var err error
	if c.AlertID, err = strconv.ParseInt(p[3], 10, 64); err != nil {
		return Choice{}, false
	}
	v := a.Selected.Value
	if v == "" {
		v = a.Value
	}
	if v == ChoiceOff {
		c.Off = true
		return c, true
	}
	for _, r := range RepeatChoices { // only what the list offers
		if v == strconv.Itoa(int(r.D/time.Second)) {
			c.Repeat = r.D
			return c, true
		}
	}
	return Choice{}, false
}

func (k *Socket) handle(ctx context.Context, in interaction) {
	c, ok := in.choice()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	text := k.On(ctx, c)
	if text == "" {
		return
	}
	var err error
	if k.Slack.Threads() {
		err = k.Slack.Reply(ctx, in.Container.ChannelID, in.Container.MessageTS, text)
	} else {
		err = k.respond(ctx, in.ResponseURL, in.Container.MessageTS, text)
	}
	if err != nil {
		k.Log.Warn("slack socket mode: reply not sent", "err", err)
	}
}

// respond answers through the interaction's response URL, in the message's thread. The URL is a
// credential and must be Slack's.
func (k *Socket) respond(ctx context.Context, u, ts, text string) error {
	if !strings.HasPrefix(u, k.hooksURL) {
		return errors.New("response URL is not Slack's")
	}
	b, _ := json.Marshal(map[string]any{"text": text, "response_type": "in_channel", "replace_original": false, "thread_ts": ts})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return errors.New("response URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := k.Slack.Client.Do(req)
	if err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), u, "<response URL>"))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("response URL answered %d", resp.StatusCode)
	}
	return nil
}
