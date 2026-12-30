package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// fakeSlackAPI answers chat.postMessage like the Web API.
type fakeSlackAPI struct {
	mu      sync.Mutex
	posts   []map[string]any
	answers []string // queued "ok" or an error code, then "ok"
	n       int
}

func (f *fakeSlackAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/chat.postMessage" || r.Header.Get("Authorization") != "Bearer xoxb-test" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var m map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &m)
	f.mu.Lock()
	defer f.mu.Unlock()
	ans := "ok"
	if len(f.answers) > 0 {
		ans, f.answers = f.answers[0], f.answers[1:]
	}
	if ans != "ok" {
		_, _ = io.WriteString(w, `{"ok":false,"error":"`+ans+`"}`)
		return
	}
	f.n++
	f.posts = append(f.posts, m)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": m["channel"], "ts": "1766000000.00010" + string(rune('0'+f.n))})
}

func TestBotDelivery(t *testing.T) {
	if err := CheckChannels(Channels{"default": "C0DEF", "prod": "C0PROD"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Channels{{}, {"qa": "C1"}, {"prod": "#alerts"}, {"prod": ""}} {
		if CheckChannels(bad) == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	api0 := &fakeSlackAPI{answers: []string{"ratelimited"}}
	srv := httptest.NewServer(api0)
	defer srv.Close()
	reads := 0
	s := NewSlackBot(Channels{"default": "C0DEF", "prod": "C0PROD"}, Bot{API: srv.URL + "/api",
		Token: func(context.Context) (string, error) { reads++; return "xoxb-test", nil }}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.MinInterval = 0
	s.Retries = 1
	results := make(chan Result, 4)
	s.SetOnResult(func(r Result) { results <- r })
	ctx, cancel := context.WithCancel(context.Background())
	go s.Run(ctx)
	if !s.Threads() {
		t.Fatal("bot delivery has threads")
	}
	s.Notify(Event{ID: 7, Env: api.EnvProd, Host: "db-prod-01", Severity: Critical, Text: "agent db-prod-01 is offline"})
	var r Result
	select {
	case r = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
	}
	if r.Status != StatusSent || r.Channel != "prod" || r.ChannelID != "C0PROD" || r.TS == "" || r.Attempts != 2 {
		t.Fatalf("result %+v", r) // ratelimited once, then posted
	}
	if err := s.Reply(context.Background(), r.ChannelID, r.TS, "요약: 디스크가 찼다"); err != nil {
		t.Fatal(err)
	}
	api0.mu.Lock()
	if len(api0.posts) != 2 || fallback(mustJSON(api0.posts[0])) != "[CRITICAL][prod] agent db-prod-01 is offline" ||
		api0.posts[1]["thread_ts"] != r.TS || api0.posts[1]["channel"] != "C0PROD" || api0.posts[1]["text"] != "요약: 디스크가 찼다" {
		t.Fatalf("posts %+v", api0.posts)
	}
	api0.answers = []string{"invalid_auth"}
	api0.mu.Unlock()
	// a bad token is not retried, and the token never appears in the error
	s.Notify(Event{ID: 8, Env: api.EnvDev, Severity: Warning, Text: "x"})
	select {
	case r = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
	}
	if r.Status != StatusFailed || r.Attempts != 1 || r.Channel != "default" || !strings.Contains(r.Err, "invalid_auth") || strings.Contains(r.Err, "xoxb") {
		t.Fatalf("result %+v", r)
	}
	if reads < 3 {
		t.Fatalf("token read %d times: it must be read on every post", reads)
	}
	// missing_scope names the scope needed and the ones the token has
	api0.mu.Lock()
	api0.answers = []string{`missing_scope","needed":"chat:write","provided":"users:read`}
	api0.mu.Unlock()
	s.Notify(Event{ID: 9, Env: api.EnvDev, Severity: Warning, Text: "x"})
	select {
	case r = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
	}
	if r.Status != StatusFailed || r.Attempts != 1 || r.Err != "slack: missing_scope (needed chat:write, token has users:read)" {
		t.Fatalf("result %+v", r)
	}
	cancel()
	<-s.Done()

	hooks := NewSlack(Webhooks{"default": srv.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if hooks.Threads() || hooks.Reply(context.Background(), "C", "1", "x") == nil {
		t.Fatal("webhooks have no threads")
	}
	noTok := NewSlackBot(Channels{"default": "C0DEF"}, Bot{API: srv.URL + "/api",
		Token: func(context.Context) (string, error) { return "", errors.New("not set") }}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := noTok.Reply(context.Background(), "C0DEF", "1", "x"); err == nil || !strings.Contains(err.Error(), "bot token") {
		t.Fatalf("no token: %v", err)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
