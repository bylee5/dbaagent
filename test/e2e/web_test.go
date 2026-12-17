package e2e

import (
	"crypto/tls"
	"encoding/base32"
	"encoding/json"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/webauth"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// webClient is a browser stand-in: cookies, Origin on POST, CSRF from the last page.
type webClient struct {
	t    *testing.T
	base string
	c    *http.Client
	csrf string
	body string
	code int
	at   string // path of the final URL
}

func (e *env) startWeb(t *testing.T) string {
	t.Helper()
	tc, err := e.srv.WebTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tc)
	if err != nil {
		t.Fatal(err)
	}
	go e.srv.ServeWeb(e.ctx, ln)
	return "https://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

func (e *env) newWebClient(t *testing.T, base string) *webClient {
	jar, _ := cookiejar.New(nil)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.ca.Pool(), ServerName: "localhost"}}
	t.Cleanup(tr.CloseIdleConnections)
	return &webClient{t: t, base: base, c: &http.Client{Jar: jar, Transport: tr, Timeout: 20 * time.Second}}
}

var (
	reCSRF   = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	reEnroll = regexp.MustCompile(`name="enroll" value="([^"]+)"`)
	reSecret = regexp.MustCompile(`<span class="mono ink">([A-Z2-7 ]+)</span>`)
)

func (w *webClient) do(req *http.Request) *http.Response {
	w.t.Helper()
	resp, err := w.c.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	w.body, w.code, w.at = string(b), resp.StatusCode, resp.Request.URL.RequestURI()
	if m := reCSRF.FindStringSubmatch(w.body); m != nil {
		w.csrf = html.UnescapeString(m[1])
	}
	return resp
}

func (w *webClient) get(path string) *http.Response {
	req, _ := http.NewRequest("GET", w.base+path, nil)
	return w.do(req)
}

// post sends a form like a browser: same Origin, the page's CSRF token.
func (w *webClient) post(path string, form url.Values) *http.Response {
	if w.csrf != "" && form.Get("csrf") == "" {
		form.Set("csrf", w.csrf)
	}
	req, _ := http.NewRequest("POST", w.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", w.base)
	return w.do(req)
}

// api calls /api/v1 like app.js: JSON, X-CSRF-Token and Origin on writes.
func (w *webClient) api(method, path, body string, csrf bool) int {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, w.base+"/api"+path, rd)
	if method != "GET" {
		req.Header.Set("Origin", w.base)
		req.Header.Set("Content-Type", "application/json")
		if csrf {
			req.Header.Set("X-CSRF-Token", w.csrf)
		}
	}
	w.do(req)
	return w.code
}

func (w *webClient) expect(code int, at, contains string) {
	w.t.Helper()
	if w.code != code || (at != "" && !strings.HasPrefix(w.at, at)) || !strings.Contains(w.body, contains) {
		w.t.Fatalf("got %d at %s, want %d at %s containing %q:\n%.600s", w.code, w.at, code, at, contains, w.body)
	}
}

func (w *webClient) login(user, pw string) {
	w.t.Helper()
	w.csrf = ""
	w.post("/auth/login", url.Values{"user": {user}, "password": {pw}})
}

func totpNow(secret []byte, ahead int64) string {
	return webauth.Code(secret, webauth.Step(time.Now())+ahead)
}

func TestWebLoginFlow(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	temp, err := e.op.CreateWebUser(e.ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)

	// not logged in: API is 401, pages go to the login page; security headers everywhere
	if w.api("GET", "/v1/whoami", "", false) != 401 {
		t.Fatalf("whoami without session: %d", w.code)
	}
	resp := w.get("/")
	w.expect(200, "/auth/login", `name="password"`)
	for _, h := range []string{"Content-Security-Policy", "Strict-Transport-Security", "X-Frame-Options"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("missing header %s", h)
		}
	}
	w.get("/static/app.css")
	w.expect(200, "", "--surface")

	// login without Origin is refused; wrong password gives the one message
	req, _ := http.NewRequest("POST", base+"/auth/login", strings.NewReader("user=alice&password=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w.do(req)
	w.expect(403, "", "")
	w.login("alice", "wrong-password-123")
	w.expect(401, "", "ID 또는 비밀번호가 맞지 않습니다")
	w.login("nobody", "wrong-password-123")
	w.expect(401, "", "ID 또는 비밀번호가 맞지 않습니다")

	// temporary password → new password → OTP registration → home
	w.login("alice", temp.TempPassword)
	w.expect(200, "/auth/password", `name="new"`)
	if w.api("GET", "/v1/whoami", "", false) != 401 {
		t.Fatalf("partial session reached the API: %d", w.code)
	}
	w.post("/auth/password", url.Values{"new": {""}, "confirm": {""}})
	w.expect(400, "", "비밀번호를 입력하세요")
	const pw = "correct horse battery"
	w.post("/auth/password", url.Values{"new": {pw}, "confirm": {pw}})
	w.expect(200, "/auth/enroll", `name="enroll"`)
	m := reSecret.FindStringSubmatch(w.body)
	if m == nil || reEnroll.FindStringSubmatch(w.body) == nil {
		t.Fatalf("enroll page: %.800s", w.body)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(m[1], " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	token := html.UnescapeString(reEnroll.FindStringSubmatch(w.body)[1])
	w.post("/auth/totp", url.Values{"code": {"000000"}}) // not enrolled yet: sent back to enroll
	w.expect(200, "/auth/enroll", "")
	w.post("/auth/enroll", url.Values{"enroll": {token}, "code": {"12345"}})
	w.expect(401, "", "코드가 맞지 않습니다")
	w.post("/auth/enroll", url.Values{"enroll": {token}, "code": {totpNow(secret, 0)}})
	w.expect(200, "/", "alice")

	// the allowlisted API with session identity
	if w.api("GET", "/v1/whoami", "", false) != 200 || !strings.Contains(w.body, `"alice"`) {
		t.Fatalf("whoami: %d %s", w.code, w.body)
	}
	w.get("/") // page carries the CSRF token
	for path, want := range map[string]int{"/v1/secrets": 404, "/v1/vault/rekey": 404, "/v1/web/users": 404, "/v1/agents": 200} {
		if got := w.api("GET", path, "", false); got != want {
			t.Errorf("GET %s: %d, want %d", path, got, want)
		}
	}
	if got := w.api("POST", "/v1/jobs", `{"hostname":"db1","type":"backup"}`, false); got != 403 {
		t.Errorf("POST without CSRF: %d", got)
	}
	if got := w.api("POST", "/v1/jobs", `{"hostname":"db1","type":"exporter_install"}`, true); got != 403 || !strings.Contains(w.body, "not available on the web") {
		t.Errorf("exporter_install from the web: %d %s", got, w.body)
	}
	if got := w.api("POST", "/v1/jobs", `{"hostname":"db1","type":"backup"}`, true); got != 404 {
		t.Errorf("backup of an unknown host: %d %s", got, w.body)
	}

	// audit: web actions carry via=web and the IP
	logins, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Actor: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	var acts []string
	for _, a := range logins {
		acts = append(acts, a.Action)
		if !strings.Contains(string(a.Params), `"via":"web"`) || !strings.Contains(string(a.Params), `"ip":"127.0.0.1"`) {
			t.Errorf("%s params: %s", a.Action, a.Params)
		}
	}
	if got := strings.Join(acts, ","); got != "web.login,web.totp_enroll,web.login_failed,web.password,web.login_failed" {
		t.Errorf("audit: %s", got)
	}

	// logout ends the session
	w.post("/auth/logout", url.Values{})
	w.expect(200, "/auth/login", `name="password"`)
	if w.api("GET", "/v1/whoami", "", false) != 401 {
		t.Fatalf("whoami after logout: %d", w.code)
	}

	// second login: the TOTP step used at enrollment is not accepted again
	w.login("alice", pw)
	w.expect(200, "/auth/totp", `name="code"`)
	w.post("/auth/totp", url.Values{"code": {totpNow(secret, 1)}})
	w.expect(200, "/", "alice")

	// dbactl reset ends the web session
	if _, err := e.op.ResetWebUser(e.ctx, "alice", false); err != nil {
		t.Fatal(err)
	}
	if w.api("GET", "/v1/whoami", "", false) != 401 {
		t.Fatalf("whoami after reset: %d", w.code)
	}
}

// TestWebNoLockout: wrong passwords never lock an account, any non-empty password is
// accepted, the ID included (docs/webui.md 4.3, 4.6); only the per-IP limit slows guessing.
func TestWebNoLockout(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "bob", Env: api.EnvProd, Role: api.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	temp, err := e.op.CreateWebUser(e.ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)
	for i := 0; i < 6; i++ {
		w.login("bob", "wrong-password-123")
		w.expect(401, "", "ID 또는 비밀번호가 맞지 않습니다")
	}
	w.login("bob", temp.TempPassword) // "bob"
	w.expect(200, "/auth/password", `name="new"`)
	w.post("/auth/password", url.Values{"new": {"bob"}, "confirm": {"bob"}}) // the ID, kept as is
	w.expect(200, "/auth/enroll", `name="enroll"`)
	if locks, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Action: "web.lock"}); err != nil || len(locks) != 0 {
		t.Fatalf("web.lock audit: %v %+v", err, locks)
	}
	if fails, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Action: "web.login_failed"}); err != nil || len(fails) != 6 {
		t.Fatalf("web.login_failed audit: %v %d", err, len(fails))
	}
	if u, err := e.store.GetWebUser(e.ctx, "bob"); err != nil || u.LockedUntil != nil {
		t.Fatalf("locked: %v %+v", err, u)
	}
	// the per-IP limit: 10 attempts a minute (7 used above)
	for i := 0; i < 3; i++ {
		w.login("x", "y")
	}
	w.login("x", "y")
	w.expect(429, "", "너무 많습니다")
}

// webFirstLogin creates a web account and walks its first login: temporary password, new
// password, OTP enrollment. It returns the logged-in client.
func (e *env) webFirstLogin(t *testing.T, base, user string) *webClient {
	t.Helper()
	temp, err := e.op.CreateWebUser(e.ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	w := e.newWebClient(t, base)
	w.login(user, temp.TempPassword)
	w.expect(200, "/auth/password", "")
	const pw = "correct horse battery staple"
	w.post("/auth/password", url.Values{"new": {pw}, "confirm": {pw}})
	w.expect(200, "/auth/enroll", `name="enroll"`)
	m, tok := reSecret.FindStringSubmatch(w.body), reEnroll.FindStringSubmatch(w.body)
	if m == nil || tok == nil {
		t.Fatalf("enroll page: %.800s", w.body)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(m[1], " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	w.post("/auth/enroll", url.Values{"enroll": {html.UnescapeString(tok[1])}, "code": {totpNow(secret, 0)}})
	w.expect(200, "/", user)
	return w
}

// TestWebJobFlow follows a person through the web (docs/webui.md 11): first login, the
// repository's newest build in the inventory, the new job page's version list from a
// pkg_versions job, a prod update that needs the hostname typed, cancel, and the audit trail
// marked via=web.
func TestWebJobFlow(t *testing.T) {
	e := startController(t)
	base := e.startWeb(t)
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"mysql84": {build("mysql", "8.4.4"), build("mysql", "8.4.5")},
			"mysqlsh": {build("mysql-shell", "8.4.5")},
		},
		installed: map[string]pkgmgr.NEVRA{"mysql": build("mysql", "8.4.4")},
	}
	e.startAgentWith(t, "db-prod-01", api.EnvProd, fake)
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvProd, Role: api.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	w := e.webFirstLogin(t, base, "alice")

	// the inventory carries the repository's newest build of the installed major (step 4)
	waitInventory(t, e, "db-prod-01", func(inv *api.Inventory) bool {
		for _, p := range inv.Packages {
			if p.Name == "mysql" && p.Latest == "2:8.4.5-1.DBA" {
				return true
			}
		}
		return false
	})

	// the manual backup page lists servers with an engine (this agent reports none) and the rules
	w.get("/backups/new?host=db-prod-01")
	w.expect(200, "/backups/new", "엔진이 설치된 서버가 없습니다")
	if !strings.Contains(w.body, "backup|prod||") {
		t.Fatalf("rules missing from the page")
	}
	// the old new job page sends bookmarks to where those jobs are made now
	w.get("/jobs/new?type=backup&host=db-prod-01")
	w.expect(200, "/backups/new?host=db-prod-01", "수동 DB백업")
	w.get("/jobs/new?type=restore_test&source=db-prod-01&backup=b-1")
	w.expect(200, "/restore?", "data-restore-form")
	if !strings.Contains(w.at, "test=1") || !strings.Contains(w.at, "backup=b-1") {
		t.Fatalf("restore_test redirect: %s", w.at)
	}
	w.get("/jobs/new?type=update")
	w.expect(200, "/packages", "")

	// the version list: a pkg_versions job created and polled through the web API
	jobID := func() string {
		var j api.Job
		if err := json.Unmarshal([]byte(w.body), &j); err != nil || j.ID == "" {
			t.Fatalf("job: %v %s", err, w.body)
		}
		return j.ID
	}
	if w.api("POST", "/v1/jobs", `{"hostname":"db-prod-01","type":"pkg_versions","params":{"repo":"mysql84"}}`, true) != 201 {
		t.Fatalf("pkg_versions: %d %s", w.code, w.body)
	}
	pv := jobID()
	var d api.JobDetail
	waitFor(t, func() bool {
		if w.api("GET", "/v1/jobs/"+pv, "", false) != 200 {
			t.Fatalf("poll: %d %s", w.code, w.body)
		}
		_ = json.Unmarshal([]byte(w.body), &d)
		return d.Job.State.Terminal()
	})
	var res api.PkgVersionsResult
	if d.Job.State != api.JobSucceeded || json.Unmarshal(d.Job.Result, &res) != nil || len(res.Versions) != 2 || res.Installed != "2:8.4.4-1.DBA" {
		t.Fatalf("versions: %s %s %+v", d.Job.State, d.Job.Message, res)
	}

	// package jobs are made by changes and rollouts, not one by one from the web
	w.get("/backups/new") // a fresh CSRF token, as the page would have
	nb := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if w.api("POST", "/v1/jobs", `{"hostname":"db-prod-01","type":"update","params":{"engine":"mysql"},"confirm":"db-prod-01"}`, true) != 403 {
		t.Fatalf("update job from the web: %d %s", w.code, w.body)
	}
	// an in-place restore on prod needs the hostname typed, exactly
	body := `{"hostname":"db-prod-01","type":"restore","params":{"engine":"mysql","mode":"in-place","backup_id":"b-x","source_host":"db-prod-01","source_env":"prod"},"not_before":"` + nb + `"`
	if w.api("POST", "/v1/jobs", body+`}`, true) != 428 {
		t.Fatalf("without confirm: %d %s", w.code, w.body)
	}
	if w.api("POST", "/v1/jobs", body+`,"confirm":"db-prod-1"}`, true) != 428 {
		t.Fatalf("wrong confirm: %d %s", w.code, w.body)
	}
	// confirmed, it reaches the restore plan, which refuses a backup that does not exist
	if w.api("POST", "/v1/jobs", body+`,"confirm":"db-prod-01"}`, true) != 400 || !strings.Contains(w.body, "restore checks failed") {
		t.Fatalf("with confirm: %d %s", w.code, w.body)
	}
	// a job waiting for its start can be canceled
	if w.api("POST", "/v1/jobs", `{"hostname":"db-prod-01","type":"pkg_versions","params":{"repo":"mysql84"},"not_before":"`+nb+`"}`, true) != 201 {
		t.Fatalf("pending job: %d %s", w.code, w.body)
	}
	up := jobID()
	w.get("/jobs/" + up)
	w.expect(200, "/jobs/"+up, "db-prod-01")
	if !strings.Contains(w.body, "data-cancel-job") {
		t.Fatalf("a pending job has no cancel button")
	}
	if w.api("POST", "/v1/jobs/"+up+"/cancel", "", true) != 200 {
		t.Fatalf("cancel: %d %s", w.code, w.body)
	}
	if got := e.wait(t, up); got.Job.State != api.JobCanceled {
		t.Fatalf("after cancel: %s", got.Job.State)
	}

	// the audit trail: every web action says so, with the address
	as, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Actor: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, a := range as {
		if !strings.HasPrefix(a.Action, "job.") {
			continue
		}
		seen[a.Action]++
		if !strings.Contains(string(a.Params), `"via":"web"`) || !strings.Contains(string(a.Params), `"ip":"127.0.0.1"`) {
			t.Errorf("%s %s: %s", a.Action, a.Target, a.Params)
		}
	}
	if seen["job.create"] != 2 || seen["job.cancel"] != 1 {
		t.Errorf("job audit: %v", seen)
	}
	w.get("/audit?actor=alice")
	w.expect(200, "/audit", "job.cancel")
}
