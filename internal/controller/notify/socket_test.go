package notify

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// fakeSocketSlack is Slack with Socket Mode: the Web API calls, the WebSocket and response URLs.
type fakeSocketSlack struct {
	t       *testing.T
	srv     *httptest.Server
	opens   atomic.Int32
	conns   chan *srvConn
	replies chan map[string]any // chat.postMessage and response URL bodies, with "path"
	fail    atomic.Value        // apps.connections.open error code, "" ok
}

type srvConn struct {
	c net.Conn
	r *bufio.Reader
}

func newFakeSocketSlack(t *testing.T) *fakeSocketSlack {
	f := &fakeSocketSlack{t: t, conns: make(chan *srvConn, 10), replies: make(chan map[string]any, 10)}
	f.fail.Store("")
	f.srv = httptest.NewUnstartedServer(f)
	f.srv.EnableHTTP2 = false
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSocketSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/apps.connections.open":
		f.opens.Add(1)
		if e := f.fail.Load().(string); e != "" || r.Header.Get("Authorization") != "Bearer app-test" {
			_, _ = io.WriteString(w, `{"ok":false,"error":"`+e+`"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": "wss" + strings.TrimPrefix(f.srv.URL, "https") + "/link/?ticket=secret-ticket"})
	case "/link/":
		if r.URL.Query().Get("ticket") != "secret-ticket" || r.Header.Get("Sec-WebSocket-Version") != "13" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			f.t.Error(err)
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+wsAccept(r.Header.Get("Sec-WebSocket-Key"))+"\r\n\r\n")
		f.conns <- &srvConn{c: c, r: rw.Reader}
	default: // chat.postMessage, /respond/…
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		m["path"] = r.URL.Path
		f.replies <- m
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1.2"}`)
	}
}

func (s *srvConn) send(t *testing.T, first byte, b string) {
	t.Helper()
	f := []byte{first}
	if len(b) < 126 {
		f = append(f, byte(len(b)))
	} else {
		f = binary.BigEndian.AppendUint16(append(f, 126), uint16(len(b)))
	}
	if _, err := s.c.Write(append(f, b...)); err != nil {
		t.Fatal(err)
	}
}

// read returns the next frame of the client, unmasked.
func (s *srvConn) read(t *testing.T) (op byte, b string) {
	t.Helper()
	_ = s.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	h := make([]byte, 2)
	if _, err := io.ReadFull(s.r, h); err != nil {
		t.Fatal(err)
	}
	if h[1]&0x80 == 0 || h[1]&0x7F > 125 {
		t.Fatalf("client frame %x: not masked, or longer than the test reads", h)
	}
	p := make([]byte, 4+int(h[1]&0x7F))
	if _, err := io.ReadFull(s.r, p); err != nil {
		t.Fatal(err)
	}
	for i := range p[4:] {
		p[4+i] ^= p[i%4]
	}
	return h[0] & 0x0F, string(p[4:])
}

func wait[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s in 10s", what)
		panic("unreachable")
	}
}

func envelope(id, user, block, value, respond string) string {
	b, _ := json.Marshal(map[string]any{"type": "interactive", "envelope_id": id, "payload": map[string]any{
		"type": "block_actions", "user": map[string]any{"id": user, "username": "ben<!here>"}, "response_url": respond,
		"container": map[string]any{"message_ts": "1766.1", "channel_id": "C1"},
		"actions":   []map[string]any{{"action_id": "alert_rule", "block_id": block, "selected_option": map[string]any{"value": value}}}}})
	return string(b)
}

func TestSocketMode(t *testing.T) {
	f := newFakeSocketSlack(t)
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())

	// an HTTP proxy that only knows CONNECT
	var tunnels atomic.Int32
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		tunnels.Add(1)
		c, _, _ := http.NewResponseController(w).Hijack()
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, c); up.Close() }()
		_, _ = io.Copy(c, up)
		c.Close()
	}))
	defer px.Close()
	pu, _ := url.Parse(px.URL)
	pu.User = url.UserPassword("u", "p")

	var logs syncBuf
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sl := NewSlackBot(Channels{"default": "C1"}, Bot{API: f.srv.URL + "/api", Token: func(context.Context) (string, error) { return "bot-test", nil }}, log)
	sl.Client = f.srv.Client()
	got := make(chan Choice, 10)
	tokErr := atomic.Bool{}
	tokErr.Store(true)
	k := &Socket{API: f.srv.URL + "/api", Slack: sl, Log: log, TLS: &tls.Config{RootCAs: pool}, Proxy: http.ProxyURL(pu),
		retryMin: 10 * time.Millisecond, retryMax: 40 * time.Millisecond, hooksURL: f.srv.URL + "/respond/",
		Token: func(context.Context) (string, error) {
			if tokErr.Load() {
				return "", errors.New("not set")
			}
			return "app-test", nil
		},
		On: func(_ context.Context, c Choice) string { got <- c; return "바꿨습니다" }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { k.Run(ctx); close(done) }()
	time.Sleep(200 * time.Millisecond) // several attempts without a token
	if n := strings.Count(logs.String(), "not connected"); n != 1 || f.opens.Load() != 0 {
		t.Fatalf("the same error logged %d times (want 1), %d opens", n, f.opens.Load())
	}
	tokErr.Store(false)

	c := wait(t, "connection", f.conns)
	c.send(t, 0x81, `{"type":"hello"}`)
	c.send(t, 0x89, "beat") // ping
	if op, b := c.read(t); op != wsPong || b != "beat" {
		t.Fatalf("answer to a ping: %d %q", op, b)
	}
	// a choice in two frames with a ping between them
	e := envelope("e1", "U1", "alert_rule|prod|replica.lag|42", "21600", "")
	c.send(t, 0x01, e[:50])
	c.send(t, 0x89, "")
	c.send(t, 0x80, e[50:])
	if op, _ := c.read(t); op != wsPong {
		t.Fatalf("op %d, want a pong", op)
	}
	if op, b := c.read(t); op != wsText || b != `{"envelope_id":"e1"}` {
		t.Fatalf("ack: %d %q", op, b)
	}
	if ch := wait(t, "choice", got); ch != (Choice{Env: "prod", Kind: "replica.lag", AlertID: 42, Repeat: 6 * time.Hour, UserID: "U1", User: "ben!here"}) {
		t.Fatalf("choice %+v", ch)
	}
	if r := wait(t, "reply", f.replies); r["path"] != "/api/chat.postMessage" || r["thread_ts"] != "1766.1" || r["channel"] != "C1" || r["text"] != "바꿨습니다" {
		t.Fatalf("reply %v", r)
	}
	// what is not a choice of the list is acked and ignored
	for _, bad := range [][3]string{{"U1", "alert_rule|prod|replica.lag|42", "7"}, {"U1", "other|prod|x|1", "off"}, {"", "alert_rule|prod|replica.lag|42", "off"}} {
		c.send(t, 0x81, envelope("bad", bad[0], bad[1], bad[2], ""))
		if _, b := c.read(t); b != `{"envelope_id":"bad"}` {
			t.Fatalf("ack %q", b)
		}
	}
	// Slack asks to reconnect
	c.send(t, 0x81, `{"type":"disconnect","reason":"refresh_requested"}`)
	c = wait(t, "second connection", f.conns)
	c.send(t, 0x81, `{"type":"hello"}`)
	c.send(t, 0x81, envelope("e2", "W2", "alert_rule|global|vault.rekey|0", "off", ""))
	if ch := wait(t, "choice", got); !ch.Off || ch.Env != "global" || ch.UserID != "W2" {
		t.Fatalf("choice %+v (a bad one got through?)", ch)
	}
	wait(t, "reply", f.replies)

	// webhook delivery answers through the response URL, and only Slack's
	sl.bot = nil
	c.send(t, 0x81, envelope("e3", "U1", "alert_rule|dev|replica.lag|1", "1800", "https://evil.example/respond/x"))
	wait(t, "choice", got)
	c.send(t, 0x81, envelope("e4", "U1", "alert_rule|dev|replica.lag|1", "604800", f.srv.URL+"/respond/x"))
	wait(t, "choice", got)
	if r := wait(t, "reply", f.replies); r["path"] != "/respond/x" || r["replace_original"] != false || r["thread_ts"] != "1766.1" {
		t.Fatalf("reply %v", r)
	}
	// the link is cut
	c.c.Close()
	c = wait(t, "third connection", f.conns)
	cancel()
	wait(t, "stop", done)
	if tunnels.Load() != 3 {
		t.Fatalf("%d tunnels through the proxy, want 3", tunnels.Load())
	}
	for _, secret := range []string{"secret-ticket", "app-test", "evil.example"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("%s in the log:\n%s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "response URL is not Slack's") {
		t.Fatalf("the foreign response URL was not refused:\n%s", logs.String())
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestSocketRefusals(t *testing.T) {
	f := newFakeSocketSlack(t)
	sl := NewSlack(Webhooks{"default": "https://x"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sl.Client = f.srv.Client()
	k := &Socket{API: f.srv.URL + "/api", Slack: sl, Token: func(context.Context) (string, error) { return "app-test", nil }}
	f.fail.Store("invalid_auth")
	if _, err := k.open(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid_auth") {
		t.Fatalf("open: %v", err)
	}
	for _, u := range []string{"ws://slack.example/x", "http://127.0.0.1/", "ws://localhost/x", ":", ""} {
		if _, err := dialWS(t.Context(), u, nil, nil); err == nil {
			t.Fatalf("dialed %q", u)
		}
	}
	// a certificate that is not trusted
	if _, err := dialWS(t.Context(), "wss"+strings.TrimPrefix(f.srv.URL, "https")+"/link/?ticket=secret-ticket", nil, nil); err == nil || strings.Contains(err.Error(), "ticket") {
		t.Fatalf("untrusted: %v", err)
	}
	for name, frame := range map[string][]byte{
		"masked": {0x81, 0x80, 0, 0, 0, 0}, "reserved bit": {0xC1, 0}, "too large": {0x81, 127, 0, 0, 0, 1, 0, 0, 0, 0},
		"loose continuation": {0x80, 0}, "split ping": {0x09, 0}, "binary": {0x82, 0}, "not UTF-8": {0x81, 1, 0xFF}, "close": {0x88, 0},
	} {
		a, b := net.Pipe()
		go func() { _, _ = b.Write(frame); b.Close() }()
		if m, err := (&wsConn{c: a, r: bufio.NewReader(a)}).ReadText(); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("%s: %q, %v", name, m, err)
		}
		a.Close()
	}
}

func TestInteractivePayload(t *testing.T) {
	e := Event{ID: 42, Env: api.EnvProd, Severity: Critical, Kind: "replica.lag", Title: "복제 지연", Text: "늦습니다.\n서버: db", Body: "늦습니다.\n서버: `db`"}
	att := InteractivePayload(e)["attachments"].([]map[string]any)[0]
	b, _ := json.Marshal(att)
	for _, want := range []string{`"color":"#B42318"`, `"fallback":"[CRITICAL][prod] 복제 지연: 늦습니다. / 서버: db"`, `*[CRITICAL][prod] 복제 지연*\n늦습니다.\n서버: ` + "`db`",
		`"block_id":"alert_rule|prod|replica.lag|42"`, `"value":"1800"`, `"value":"21600"`, `"value":"86400"`, `"value":"604800"`, `이 종류 끄기 (prod)`, `"value":"off"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
	if att["title"] != nil || att["text"] != nil {
		t.Error("title and text beside blocks")
	}
	e.Kind = ""
	if att := InteractivePayload(e)["attachments"].([]map[string]any)[0]; att["blocks"] != nil || att["title"] == nil {
		t.Error("an alert without a kind has a list")
	}
	parts := sections(strings.Repeat(strings.Repeat("가", 1000)+"\n", 5) + strings.Repeat("나", 4000))
	if len(parts) != 4 {
		t.Fatalf("%d parts", len(parts))
	}
	for _, p := range parts {
		if n := len([]rune(p)); n > sectionMax || n == 0 {
			t.Fatalf("a part of %d", n)
		}
	}
}
