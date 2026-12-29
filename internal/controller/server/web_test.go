package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// webEnv is a Server for the page tests: a memory store, a fixed clock (settable through clock),
// no listeners, CA or vault, and the web handler.
type webEnv struct {
	t     *testing.T
	ctx   context.Context
	s     *Server
	st    *store.Mem
	h     http.Handler
	clock time.Time
}

func newWebEnv(t *testing.T, clock time.Time) *webEnv {
	t.Helper()
	e := &webEnv{t: t, ctx: context.Background(), st: store.NewMem(), clock: clock}
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	e.s = &Server{cfg: cfg, store: e.st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return e.clock }, notify: newNotifier(), alerts: notify.Nop{}}
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	e.h = h
	return e
}

// user gives a web account a role in env, making the account on its first role.
func (e *webEnv) user(name string, env api.Env, role api.Role) {
	e.t.Helper()
	if err := e.st.SetUserRole(e.ctx, api.UserRole{User: name, Env: env, Role: role}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.GetWebUser(e.ctx, name); err == nil {
		return
	}
	if err := e.st.CreateWebUser(e.ctx, store.WebUser{User: name, PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
		e.t.Fatal(err)
	}
}

// webTestServer is a webEnv with carol, a viewer in dev.
func webTestServer(t *testing.T) (*Server, http.Handler, *time.Time) {
	t.Helper()
	e := newWebEnv(t, time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
	e.user("carol", api.EnvDev, api.RoleViewer)
	return e.s, e.h, &e.clock
}

func (s *Server) testSession(t *testing.T, stage string) (*http.Cookie, store.WebSession) {
	return s.testSessionFor(t, "carol", stage)
}

func (s *Server) testSessionFor(t *testing.T, user, stage string) (*http.Cookie, store.WebSession) {
	t.Helper()
	rec := httptest.NewRecorder()
	sess, err := s.startSession(rec, httptest.NewRequest("GET", "/", nil), user, stage)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Result().Cookies()[0], sess
}

func call(h http.Handler, method, path string, c *http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	if c != nil {
		req.AddCookie(c)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebSessionExpiry(t *testing.T) {
	s, h, clock := webTestServer(t)
	ctx := context.Background()
	c, sess := s.testSession(t, store.SessionFull)
	if c.Name != webCookie || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie flags: %+v", c)
	}
	t0 := *clock
	bg := map[string]string{"X-Background": "1"}

	// polling does not extend the idle limit
	*clock = t0.Add(20 * time.Minute)
	if rec := call(h, "GET", "/api/v1/whoami", c, bg); rec.Code != 200 {
		t.Fatalf("whoami: %d %s", rec.Code, rec.Body)
	}
	if got, _ := s.store.GetWebSession(ctx, sess.IDHash); !got.LastSeen.Equal(t0) {
		t.Fatalf("background request touched the session: %s", got.LastSeen)
	}
	// by default a session is never ended for being idle (docs/webui.md 4.5)
	*clock = t0.Add(11 * time.Hour)
	if rec := call(h, "GET", "/api/v1/whoami", c, bg); rec.Code != 200 {
		t.Fatalf("idle session without an idle limit: %d", rec.Code)
	}
	// with web.session_idle it is
	s.cfg.Web.SessionIdle = config.Duration(30 * time.Minute)
	if rec := call(h, "GET", "/api/v1/whoami", c, bg); rec.Code != 401 {
		t.Fatalf("idle session: %d", rec.Code)
	}
	if _, err := s.store.GetWebSession(ctx, sess.IDHash); err == nil {
		t.Fatal("expired session kept")
	}

	// activity keeps it alive until the absolute limit
	c, _ = s.testSession(t, store.SessionFull)
	t1 := *clock
	for d := 25 * time.Minute; d < 12*time.Hour; d += 25 * time.Minute {
		*clock = t1.Add(d)
		if rec := call(h, "GET", "/api/v1/whoami", c, nil); rec.Code != 200 {
			t.Fatalf("active session at +%s: %d", d, rec.Code)
		}
	}
	*clock = t1.Add(12*time.Hour + time.Minute)
	if rec := call(h, "GET", "/api/v1/whoami", c, nil); rec.Code != 401 {
		t.Fatalf("session past 12h: %d", rec.Code)
	}

	// partial sessions do not reach the API or pages, and end after 5 minutes
	pc, _ := s.testSession(t, store.SessionPartial)
	if rec := call(h, "GET", "/api/v1/whoami", pc, nil); rec.Code != 401 {
		t.Fatalf("partial on API: %d", rec.Code)
	}
	if rec := call(h, "GET", "/", pc, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/auth/login" {
		t.Fatalf("partial on a page: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	*clock = clock.Add(6 * time.Minute)
	if rec := call(h, "GET", "/auth/totp", pc, nil); rec.Header().Get("Location") != "/auth/login?m=expired" {
		t.Fatalf("partial after 5m: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestWebCSRFAndRoles(t *testing.T) {
	s, h, _ := webTestServer(t)
	ctx := context.Background()
	c, sess := s.testSession(t, store.SessionFull)
	origin := "https://example.com" // httptest's Host
	cases := []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"no token", map[string]string{"Origin": origin}, 403},
		{"wrong token", map[string]string{"Origin": origin, "X-CSRF-Token": "nope"}, 403},
		{"no origin", map[string]string{"X-CSRF-Token": sess.CSRF}, 403},
		{"other origin", map[string]string{"Origin": "https://evil.example", "X-CSRF-Token": sess.CSRF}, 403},
		{"ok", map[string]string{"Origin": origin, "X-CSRF-Token": sess.CSRF}, 404}, // reaches the handler: job 1 does not exist
	}
	for _, tc := range cases {
		if rec := call(h, "POST", "/api/v1/jobs/1/cancel", c, tc.hdr); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d (%s)", tc.name, rec.Code, tc.want, rec.Body)
		}
	}
	// routes outside the allowlist do not exist on the web
	for _, p := range []string{"PUT /api/v1/roles", "POST /api/v1/tokens", "GET /api/v1/secrets", "POST /api/v1/retention/run", "PUT /api/v1/compat"} {
		m, path, _ := strings.Cut(p, " ")
		if rec := call(h, m, path, c, map[string]string{"Origin": origin, "X-CSRF-Token": sess.CSRF}); rec.Code != 404 && rec.Code != 405 {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	// an account without any role gets nothing, and its sessions end
	if err := s.store.CreateWebUser(ctx, store.WebUser{User: "dave", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	dc, dsess := s.testSessionFor(t, "dave", store.SessionFull)
	if rec := call(h, "GET", "/api/v1/whoami", dc, nil); rec.Code != 403 {
		t.Fatalf("no role: %d", rec.Code)
	}
	if _, err := s.store.GetWebSession(ctx, dsess.IDHash); err == nil {
		t.Fatal("session kept after the last role was removed")
	}
}

func TestWebClientIP(t *testing.T) {
	_, proxy, _ := net.ParseCIDR("10.0.0.0/8")
	s := &Server{}
	s.web.proxies = []*net.IPNet{proxy}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:5000"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 192.0.2.7, 10.9.9.9")
	if got := s.clientIP(r); got != "192.0.2.7" {
		t.Fatalf("via proxy: %s", got)
	}
	r.RemoteAddr = "192.0.2.50:5000" // not a proxy: its header is ignored
	if got := s.clientIP(r); got != "192.0.2.50" {
		t.Fatalf("direct: %s", got)
	}
}

// webJS is the page scripts, all of static/*.js (core.js and the domain files).
func webJS(t *testing.T) []byte {
	t.Helper()
	files, err := filepath.Glob("../web/static/*.js")
	if err != nil || len(files) < 2 {
		t.Fatalf("scripts: %v %v", files, err)
	}
	var all []byte
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	return all
}

// TestWebJSRoutesAllowed: every operator API call in the scripts is on the web allowlist, so no
// button fails with 404 (the file restore once did). A call whose path is built (a literal
// prefix + a value) must match a route whose next segment is a parameter.
// TestWebJSJobTypes: every job type the scripts create passes the web job type filter, so no page
// offers an action that ends in "not available on the web".
func TestWebJSJobTypes(t *testing.T) {
	raw := webJS(t)
	dom := map[string]bool{"button": true, "checkbox": true, "submit": true, "text": true, "number": true, "hidden": true, "radio": true}
	seen := 0
	for _, m := range regexp.MustCompile(`type:\s*'([a-z_]+)'`).FindAllStringSubmatch(string(raw), -1) {
		if dom[m[1]] {
			continue
		}
		seen++
		if !webJobTypes[m[1]] {
			t.Errorf("the scripts create %q jobs: not in webJobTypes, the web refuses them", m[1])
		}
	}
	if seen < 5 {
		t.Fatalf("found only %d job types: the pattern no longer matches the scripts", seen)
	}
}

func TestWebJSRoutesAllowed(t *testing.T) {
	raw := webJS(t)
	calls := regexp.MustCompile(`api\('(GET|POST|PUT|DELETE)',\s*'(/v1/[^'?]*)(\?[^']*)?'(\s*\+)?`).FindAllStringSubmatch(string(raw), -1)
	if len(calls) < 30 {
		t.Fatalf("found only %d calls: the pattern no longer matches the scripts", len(calls))
	}
	segs := regexp.MustCompile(`\{[^}]*\}`)
	for _, c := range calls {
		method, path, built := c[1], c[2], c[4] != "" && c[3] == "" // a value after "?" is a query
		ok := false
		for _, r := range webAPI {
			m, pat, _ := strings.Cut(r, " ")
			if m != method {
				continue
			}
			if built {
				ok = ok || (strings.HasPrefix(pat, path) && strings.HasPrefix(pat[len(path):], "{"))
			} else {
				re := regexp.MustCompile("^" + segs.ReplaceAllString(regexp.QuoteMeta(pat), "[^/]+") + "$")
				ok = ok || re.MatchString(path) || pat == path
			}
		}
		if !ok {
			t.Errorf("the scripts call %s %s (built %v): not on the web allowlist", method, path, built)
		}
	}
	// the file restore reaches its handler: it answers for the (missing) host, not "no route"
	s, h, _ := webTestServer(t)
	c, sess := s.testSession(t, store.SessionFull)
	rec := call(h, "POST", "/api/v1/conf/restores", c, map[string]string{"Origin": "https://example.com", "X-CSRF-Token": sess.CSRF})
	if !strings.Contains(rec.Body.String(), "no agent registered") {
		t.Fatalf("POST /api/v1/conf/restores: %d %s", rec.Code, rec.Body)
	}
}
