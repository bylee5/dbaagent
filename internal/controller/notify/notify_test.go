package notify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

type sink struct {
	mu    sync.Mutex
	got   map[string][]string // path -> texts
	fails atomic.Int32        // fail this many requests with 500 first
}

func (s *sink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.fails.Add(-1) >= 0 {
		w.WriteHeader(500)
		return
	}
	var m map[string]string
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &m)
	s.mu.Lock()
	s.got[r.URL.Path] = append(s.got[r.URL.Path], m["text"])
	s.mu.Unlock()
}

func (s *sink) texts(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got[path]...)
}

func TestSlackRoutesByEnvAndRetries(t *testing.T) {
	k := &sink{got: map[string][]string{}}
	srv := httptest.NewTLSServer(k)
	defer srv.Close()
	sl := NewSlack(Webhooks{"default": srv.URL + "/default", "prod": srv.URL + "/prod"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sl.Client = srv.Client()
	sl.MinInterval = 0
	k.fails.Store(1) // the first post fails once and is retried
	ctx, cancel := context.WithCancel(context.Background())
	go sl.Run(ctx)
	sl.Notify(Event{Env: api.EnvProd, Severity: Critical, Text: "db-prod-01 offline"})
	sl.Notify(Event{Env: api.EnvDev, Severity: Warning, Text: "job failed"})
	sl.Notify(Event{Severity: Info, Text: "vault rekeyed"})
	cancel() // queued events are flushed on shutdown
	<-sl.Done()

	if p := k.texts("/prod"); len(p) != 1 || p[0] != ":red_circle: [prod] db-prod-01 offline" {
		t.Fatalf("prod: %q", p)
	}
	d := k.texts("/default")
	if len(d) != 2 || !strings.Contains(d[0], "[dev] job failed") || !strings.Contains(d[1], "[global] vault rekeyed") {
		t.Fatalf("default: %q", d)
	}
}

func TestSlackDoesNotBlock(t *testing.T) {
	sl := NewSlack(Webhooks{"default": "https://example.invalid/x"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	start := time.Now()
	for range 5000 { // nobody runs the queue
		sl.Notify(Event{Text: "x"})
	}
	if time.Since(start) > time.Second || sl.dropped.Load() != 4000 {
		t.Fatalf("blocked or wrong drop count: %v %d", time.Since(start), sl.dropped.Load())
	}
}

func TestLoadWebhooks(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "hooks.yaml")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	if w, err := LoadWebhooks(write("default: https://hooks.slack.com/a\nprod: https://hooks.slack.com/b\n")); err != nil || len(w) != 2 {
		t.Fatalf("%v %v", w, err)
	}
	for _, bad := range []string{"qa: https://x/y\n", "prod: http://x/y\n", "{}\n"} {
		if _, err := LoadWebhooks(write(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// TestSlackResults: every recorded event reports how its delivery ended, with the channel key
// and attempts, never the webhook URL.
func TestSlackResults(t *testing.T) {
	k := &sink{got: map[string][]string{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(404)
			return
		}
		k.ServeHTTP(w, r)
	}))
	defer srv.Close()
	sl := NewSlack(Webhooks{"prod": srv.URL + "/prod", "stg": srv.URL + "/bad"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sl.Client = srv.Client()
	sl.MinInterval = 0
	k.fails.Store(1)
	var mu sync.Mutex
	got := map[int64]Result{}
	sl.SetOnResult(func(r Result) { mu.Lock(); got[r.ID] = r; mu.Unlock() })
	ctx, cancel := context.WithCancel(context.Background())
	go sl.Run(ctx)
	sl.Notify(Event{ID: 1, Env: api.EnvProd, Severity: Critical, Text: "a"}) // 500 then ok
	sl.Notify(Event{ID: 2, Env: api.EnvStg, Severity: Warning, Text: "b"})   // 404: no retry
	sl.Notify(Event{ID: 3, Env: api.EnvDev, Severity: Warning, Text: "c"})   // no dev, no default
	sl.Notify(Event{Env: api.EnvProd, Severity: Info, Text: "not recorded"})
	cancel()
	<-sl.Done()
	mu.Lock()
	defer mu.Unlock()
	if r := got[1]; r.Status != StatusSent || r.Channel != "prod" || r.Attempts != 2 || r.At.IsZero() {
		t.Errorf("sent %+v", r)
	}
	if r := got[2]; r.Status != StatusFailed || r.Channel != "stg" || r.Attempts != 1 || r.Err != "slack answered 404" {
		t.Errorf("failed %+v", r)
	}
	if r := got[3]; r.Status != StatusNoChannel || r.Channel != "" || r.Attempts != 0 {
		t.Errorf("no channel %+v", r)
	}
	if len(got) != 3 {
		t.Errorf("results %+v", got)
	}
	for _, r := range got {
		if strings.Contains(r.Err, srv.URL) {
			t.Errorf("webhook URL in %+v", r)
		}
	}

	// a full queue reports the dropped event at once
	full := NewSlack(Webhooks{"default": srv.URL + "/prod"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var dropped atomic.Int32
	full.SetOnResult(func(r Result) {
		if r.Status == StatusDropped {
			dropped.Add(1)
		}
	})
	for i := 0; i < 1001; i++ {
		full.Notify(Event{ID: int64(i + 1), Text: "x"})
	}
	if dropped.Load() != 1 {
		t.Errorf("dropped %d", dropped.Load())
	}
}
