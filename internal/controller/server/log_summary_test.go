package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// fakeModel answers POST /v1/messages like the Messages API.
type fakeModel struct {
	mu     sync.Mutex
	reqs   []map[string]any
	header http.Header
	answer string
}

func (f *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var m map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &m)
	f.mu.Lock()
	f.reqs, f.header = append(f.reqs, m), r.Header.Clone()
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_01", "type": "message", "role": "assistant", "model": m["model"],
		"content":     []map[string]any{{"type": "thinking", "thinking": "", "signature": "x"}, {"type": "text", "text": f.answer}},
		"stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 4321, "output_tokens": 87}})
}

// fakeSlackWeb answers chat.postMessage.
type fakeSlackWeb struct {
	mu    sync.Mutex
	posts []map[string]string
}

func (f *fakeSlackWeb) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer xoxb-lab-token-1" {
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
		return
	}
	var m map[string]string
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &m)
	f.mu.Lock()
	f.posts = append(f.posts, m)
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": m["channel"], "ts": "1766400000.000200"})
}

func TestPlainText(t *testing.T) {
	got := plainText("**무슨 일**: 디스크 🔥 가 찼다 ✅\n```\nSHOW ENGINE\n```\n볼 곳: df -h ⚠️")
	if got != "무슨 일: 디스크  가 찼다 \n\nSHOW ENGINE\n\n볼 곳: df -h" {
		t.Fatalf("%q", got)
	}
}

func TestAlertSummary(t *testing.T) {
	e := newCHEnv(t)
	ctx := context.Background()
	model := &fakeModel{answer: "**무슨 일**: db 서버 디스크가 가득 차 쓰기가 멈췄다 🔥\n근거: 10:00:01 error ...\n같은 시간대의 작업: 없음\n볼 곳: df -h"}
	msrv := httptest.NewServer(model)
	defer msrv.Close()
	slack := &fakeSlackWeb{}
	ssrv := httptest.NewServer(slack)
	defer ssrv.Close()
	on := true
	e.s.cfg.Log.Summary = config.LogSummaryConfig{Enabled: &on, Model: "claude-opus-5-5", Effort: "medium", MinSeverity: "warning",
		Window: config.Duration(30 * time.Minute), PerHost: config.Duration(10 * time.Minute), MaxInput: 64 << 10, APIURL: msrv.URL}
	for name, v := range map[string]string{logSecretModel: "sk-ant-test-key-1", logSecretSlackBot: "xoxb-lab-token-1"} {
		if w := e.as("root", "PUT", "/v1/log/secrets/"+name, api.PutSecretRequest{Value: v}); w.Code != http.StatusOK {
			t.Fatalf("secret %s: %d %s", name, w.Code, w.Body)
		}
	}
	sl := notify.NewSlackBot(notify.Channels{"default": "C0DEF", "prod": "C0PROD"},
		notify.Bot{API: ssrv.URL, Token: e.s.SlackBotToken}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sl.MinInterval = 0
	rctx, cancel := context.WithCancel(ctx)
	defer func() { cancel(); <-sl.Done() }()
	go sl.Run(rctx)
	e.s.SetNotifier(sl)
	e.s.summary = newSummaryState() // the test server is not made by New
	sumOn := true
	e.s.cfg.Log.Summary.Enabled = &sumOn // off by default (C3)

	e.insert("dba_logs_prod", "logs",
		e.row(api.EnvProd, 10*time.Minute, 1, map[string]any{"level": "error", "code": "MY-012639", "message": "InnoDB: Write to file ./ibdata1 failed: No space left on device"}),
		e.row(api.EnvProd, 9*time.Minute, 2, map[string]any{"level": "error", "code": "MY-012639", "message": "InnoDB: Write to file ./ibdata1 failed: No space left on device"}),
		e.row(api.EnvProd, 8*time.Minute, 3, map[string]any{"level": "error", "code": "MY-012639", "message": "InnoDB: Write to file ./ibdata1 failed: No space left on device"}),
		e.row(api.EnvProd, 7*time.Minute, 4, map[string]any{"level": "info", "message": "routine info line"}),
		e.row(api.EnvProd, 2*time.Hour, 5, map[string]any{"level": "error", "message": "an old error outside the window"}))
	e.insert("dba_logs_prod", "slow_queries", e.row(api.EnvProd, 5*time.Minute, 6, map[string]any{"source": "mysql_slow",
		"duration_ms": 12000, "fingerprint": "select * from orders where created_at > ?", "query": "select 1"}))
	e.insert("dba_logs_prod", "change_events",
		e.row(api.EnvProd, 6*time.Minute, 7, map[string]any{"source": "mysql_binlog", "kind": "summary", "db": "shop", "object": "orders",
			"op": "insert", "events": 40, "rows": 900000}),
		e.row(api.EnvProd, 4*time.Minute, 8, map[string]any{"source": "mysql_binlog", "kind": "ddl", "db": "shop", "object": "orders_bak",
			"op": "ddl", "events": 1, "statement": "CREATE TABLE orders_bak AS SELECT * FROM orders"}))
	e.insert("dba_logs_prod", "query_events", e.row(api.EnvProd, 3*time.Minute, 9, map[string]any{"source": "mysql_error",
		"kind": "audit", "op": "FAILED_CONNECT", "user": "app", "client": "10.0.0.9", "retcode": 1045}))
	e.insert("dba_logs_prod", "events", e.row(api.EnvProd, 5*time.Minute, 10, map[string]any{"source": "controller",
		"kind": "job", "ref": "j-77", "actor": "alice", "action": "backup", "state": "running", "text": "job j-77 (backup) on " + e.host}))

	e.s.alertHost(api.EnvProd, e.host, notify.Warning, kTest, "agent %s is offline", e.host)
	var j summaryJob
	select {
	case j = <-e.s.summary.queue:
	default:
		t.Fatal("no summary queued")
	}
	// one per server per 10 minutes; info alerts and alerts without a server are not summarized
	e.s.alertHost(api.EnvProd, e.host, notify.Warning, kTest, "again")
	e.s.alertHost(api.EnvDev, "other-"+e.host, notify.Info, kTest, "back online")
	e.s.alert(api.EnvProd, notify.Critical, kTest, "backup retention failed")
	if len(e.s.summary.queue) != 0 {
		t.Fatalf("queued %d more", len(e.s.summary.queue))
	}
	e.s.summarize(ctx, j)

	l, err := e.st.ListAlertSummaries(ctx, j.alertID)
	if err != nil || len(l) != 1 {
		t.Fatalf("summaries %+v %v", l, err)
	}
	sum := l[0]
	if sum.Status != api.SummaryDone || !sum.Posted || sum.InputTokens != 4321 || sum.OutputTokens != 87 || sum.DoneAt == nil || sum.Error != "" {
		t.Fatalf("summary %+v", sum)
	}
	if strings.ContainsAny(sum.Response, "🔥*") || !strings.HasPrefix(sum.Response, "무슨 일: db 서버 디스크") {
		t.Fatalf("response not plain %q", sum.Response)
	}
	for _, want := range []string{"[CRITICAL][prod] agent " + e.host + " is offline", "No space left on device (x3",
		"select * from orders where created_at > ?", "shop.orders insert: 900000행", "CREATE TABLE orders_bak",
		"app@10.0.0.9: 1건", "job j-77 (backup)", "</data>"} {
		if !strings.Contains(sum.Prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, sum.Prompt)
		}
	}
	if strings.Contains(sum.Prompt, "routine info line") || strings.Contains(sum.Prompt, "outside the window") {
		t.Errorf("prompt has lines it should not:\n%s", sum.Prompt)
	}
	model.mu.Lock()
	req, hdr := model.reqs[0], model.header
	model.mu.Unlock()
	if (hdr.Get("X-Api-Key") != "sk-ant-test-key-1" && hdr.Get("Authorization") != "Bearer sk-ant-test-key-1") || !strings.Contains(hdr.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Fatalf("headers %v", hdr)
	}
	if req["model"] != "claude-opus-5-5" || req["fallbacks"] != "default" || req["tools"] != nil ||
		req["output_config"].(map[string]any)["effort"] != "medium" {
		t.Fatalf("request %v", req)
	}
	slack.mu.Lock()
	posts := append([]map[string]string(nil), slack.posts...)
	slack.mu.Unlock()
	if len(posts) < 2 || posts[0]["channel"] != "C0PROD" || posts[0]["thread_ts"] != "" {
		t.Fatalf("posts %+v", posts)
	}
	var reply map[string]string
	for _, p := range posts {
		if p["thread_ts"] == "1766400000.000200" {
			reply = p
		}
	}
	if reply == nil || reply["channel"] != "C0PROD" || !strings.HasPrefix(reply["text"], "요약 (claude-opus-5-5, "+e.host+" 로그 ") ||
		!strings.Contains(reply["text"], "db 서버 디스크가 가득 차") || strings.Contains(reply["text"], "🔥") {
		t.Fatalf("reply %+v", reply)
	}
	a, _ := e.st.GetAlert(ctx, j.alertID)
	if a.Host != e.host || a.SlackChannel != "C0PROD" || a.SlackTS != "1766400000.000200" {
		t.Fatalf("alert %+v", a)
	}

	// the prompt holds prod log lines: prod viewers see the summary, not the prompt
	_ = e.st.SetUserRole(ctx, api.UserRole{User: "pview", Env: api.EnvProd, Role: api.RoleViewer})
	_ = e.st.SetUserRole(ctx, api.UserRole{User: "devonly", Env: api.EnvDev, Role: api.RoleViewer})
	path := "/v1/alerts/" + jsonNum(j.alertID) + "/summaries"
	if got := okDecode[[]api.AlertSummary](t, e.as("root", "GET", path, nil)); len(got) != 1 || got[0].Prompt == "" {
		t.Fatalf("root %+v", got)
	}
	if got := okDecode[[]api.AlertSummary](t, e.as("pview", "GET", path, nil)); len(got) != 1 || got[0].Prompt != "" || got[0].Response == "" {
		t.Fatalf("viewer %+v", got)
	}
	if w := e.as("devonly", "GET", path, nil); w.Code != http.StatusNotFound {
		t.Fatalf("dev viewer: %d", w.Code)
	}

}

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }
