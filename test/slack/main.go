// Command slack sends one example of each kind of controller alert to Slack, so the format
// (color bar, title, body with value chips) can be checked in a real channel or DM.
//
//	go run ./test/slack -list                          # the cases
//	go run ./test/slack -dry [-case agent-offline]     # print the messages, send nothing
//	read -rs DBA_SLACK_BOT_TOKEN && export DBA_SLACK_BOT_TOKEN
//	go run ./test/slack -channel U0123ABCD             # bot token: to a channel ID, or a user ID for a DM
//	read -rs DBA_SLACK_APP_TOKEN && export DBA_SLACK_APP_TOKEN
//	go run ./test/slack -channel C0123ABCD -case repl-lag -socket 5m   # with the "반복 묶기" list; prints what is chosen
//	read -rs DBA_SLACK_WEBHOOK && export DBA_SLACK_WEBHOOK
//	go run ./test/slack -webhook                       # incoming webhook: its own channel
//
// The tokens and the webhook URL are read from the environment only and never printed. The
// messages go through the controller's own delivery code (notify), one a second.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/controller/notify"
)

func main() {
	list := flag.Bool("list", false, "list the cases")
	dry := flag.Bool("dry", false, "print each message (Slack JSON) instead of sending it")
	only := flag.String("case", "", "comma-separated case names (default: all)")
	channel := flag.String("channel", "", "send with the bot token in DBA_SLACK_BOT_TOKEN to this channel or user ID")
	webhook := flag.Bool("webhook", false, "send to the incoming webhook in DBA_SLACK_WEBHOOK")
	socket := flag.Duration("socket", 0, "put the list under each message (Socket Mode, app-level token in DBA_SLACK_APP_TOKEN) and wait this long for choices; no rule is changed")
	flag.Parse()

	picked, err := pick(*only)
	if err != nil {
		fail(err)
	}
	if *list {
		for _, c := range picked {
			e := c.Event()
			fmt.Printf("%-22s %-9s %-5s %s (%s)\n", c.Name, e.Severity, envName(e), c.Title, c.Source)
		}
		return
	}
	if *dry {
		for _, c := range picked {
			m := notify.Payload(c.Event())
			if *socket > 0 {
				m = notify.InteractivePayload(c.Event())
			}
			b, _ := json.MarshalIndent(m, "", "  ")
			fmt.Printf("# %s\n%s\n", c.Name, b)
		}
		return
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var s *notify.Slack
	switch {
	case *channel != "" && *webhook:
		fail(fmt.Errorf("give -channel or -webhook, not both"))
	case *channel != "":
		tok := strings.TrimSpace(os.Getenv("DBA_SLACK_BOT_TOKEN"))
		if tok == "" {
			fail(fmt.Errorf("DBA_SLACK_BOT_TOKEN must hold the Slack bot token"))
		}
		ch := notify.Channels{"default": *channel}
		if err := notify.CheckChannels(ch); err != nil {
			fail(err)
		}
		s = notify.NewSlackBot(ch, notify.Bot{Token: func(context.Context) (string, error) { return tok, nil }}, log)
	case *webhook:
		u := strings.TrimSpace(os.Getenv("DBA_SLACK_WEBHOOK"))
		if p, err := url.Parse(u); err != nil || p.Scheme != "https" || p.Host == "" {
			fail(fmt.Errorf("DBA_SLACK_WEBHOOK must hold the webhook URL (https://hooks.slack.com/...)"))
		}
		s = notify.NewSlack(notify.Webhooks{"default": u}, log)
	default:
		fail(fmt.Errorf("give -list, -dry, -channel <ID> or -webhook"))
	}

	results := make(chan notify.Result, len(picked))
	s.SetOnResult(func(r notify.Result) { results <- r })
	ctx, cancel := context.WithCancel(context.Background())
	if *socket > 0 {
		app := strings.TrimSpace(os.Getenv("DBA_SLACK_APP_TOKEN"))
		if app == "" {
			fail(fmt.Errorf("DBA_SLACK_APP_TOKEN must hold the Slack app-level token"))
		}
		s.Interactive = true
		k := &notify.Socket{Token: func(context.Context) (string, error) { return app, nil }, Slack: s,
			Log: slog.New(slog.NewTextHandler(os.Stdout, nil)), On: func(_ context.Context, c notify.Choice) string {
				what := "반복 묶기 " + c.Repeat.String()
				if c.Off {
					what = "이 종류 끄기"
				}
				fmt.Printf("choice: %s %s %s by %s (%s)\n", c.Env, c.Kind, what, c.User, c.UserID)
				_, body := notify.Sprintf("시험입니다. 설정은 바뀌지 않았습니다.\n종류: %s\n고른 것: %s\n고른 사람: %s", c.Kind, what, c.User)
				return body
			}}
		go k.Run(ctx)
	}
	go s.Run(ctx)
	for i, c := range picked {
		e := c.Event()
		e.ID = int64(i + 1)
		s.Notify(e)
	}
	failed := 0
	for range picked {
		select {
		case r := <-results:
			c := picked[r.ID-1]
			if r.Status != notify.StatusSent {
				failed++
				fmt.Printf("%-22s %s %s\n", c.Name, r.Status, r.Err)
				continue
			}
			fmt.Printf("%-22s sent\n", c.Name)
		case <-time.After(2 * time.Minute):
			fail(fmt.Errorf("no answer from Slack in 2m"))
		}
	}
	if *socket > 0 && failed < len(picked) {
		fmt.Printf("waiting %s for choices\n", *socket)
		time.Sleep(*socket)
	}
	cancel()
	<-s.Done()
	if failed > 0 {
		fail(fmt.Errorf("%d of %d not sent", failed, len(picked)))
	}
}

func pick(names string) ([]alertCase, error) {
	if names == "" {
		return cases, nil
	}
	var out []alertCase
	for _, n := range strings.Split(names, ",") {
		n = strings.TrimSpace(n)
		found := false
		for _, c := range cases {
			if c.Name == n {
				out, found = append(out, c), true
			}
		}
		if !found {
			return nil, fmt.Errorf("no case %q (see -list)", n)
		}
	}
	return out, nil
}

func envName(e notify.Event) string {
	if e.Env == "" {
		return "global"
	}
	return string(e.Env)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "slack:", err)
	os.Exit(1)
}
