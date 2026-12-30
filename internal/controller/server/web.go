package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/change"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/web"
)

// The web UI (docs/webui.md): an HTTPS listener that serves server-rendered pages, the login
// flow, and an allowlisted part of the operator API under /api/v1/ with session identity.

const (
	webCookie        = "dba_session"
	webPartialTTL    = 5 * time.Minute // password checked, waiting for TOTP (4.2)
	webTouchEvery    = time.Minute     // last_seen is written at most this often (4.5)
	webIPAttempts    = 10              // login attempts per IP per minute (4.6)
	webPasswordSlots = 4               // concurrent argon2id checks, 64 MiB each (4.3)
	webCleanupEvery  = 5 * time.Minute
)

// webJobTypes are the job types the web UI may create (5.1). pkg_versions is read-only and
// fills the version lists. Package jobs are made by changes and rollouts (/v1/changes,
// /v1/rollouts, docs/package-view.md 4), not one by one.
var webJobTypes = map[string]bool{
	policy.JobBackup: true, policy.JobRestore: true, policy.JobRestoreTest: true, policy.JobPkgVersions: true,
	policy.JobStorageCheck: true, policy.JobRestoreCleanup: true,
	// docs/major-upgrade.md 6.3: the check changes nothing; the FCV is confirmed like a restore
	policy.JobUpgradeCheck: true, policy.JobMongoFCV: true,
	// the config apply page (docs/config-apply.md 10) and the server page's password rotation
	// (docs/credential-rotate.md); both confirmed in a dialog, the API checks role and confirm
	policy.JobConfigApply: true, policy.JobCredentialRotate: true,
}

// packageJobTypes are the jobs the new job page used to make; asked for, it points to the
// package pages instead. Schedules still run them (recurring updates).
var packageJobTypes = map[string]bool{
	policy.JobInstall: true, policy.JobUpdate: true, policy.JobAgentUpdate: true, policy.JobToolUpdate: true,
}

// webScheduleTypes are the job types web schedules may run.
var webScheduleTypes = func() map[string]bool {
	m := map[string]bool{}
	for _, set := range []map[string]bool{webJobTypes, packageJobTypes} {
		for t := range set {
			m[t] = t != policy.JobPkgVersions
		}
	}
	return m
}()

// webAPI is the allowlist of operator API routes opened to the web (5.1). Anything else
// under /api/ is 404: secrets, vault, roles, tokens, compat writes, retention, web accounts.
var webAPI = []string{
	"GET /v1/whoami",
	"GET /v1/diag/captures",
	"POST /v1/diag/captures",
	"GET /v1/diag/captures/{id}",
	"DELETE /v1/diag/captures/{id}",
	"GET /v1/diag/captures/{id}/files/{name}",
	"GET /v1/diag/captures/{id}/search",
	"GET /v1/diag/captures/{id}/download",
	"GET /v1/diag/policies",
	"GET /v1/diag/policies/{host}",
	"PUT /v1/diag/policies/{host}",
	"GET /v1/agents",
	"GET /v1/jobs",
	"GET /v1/jobs/{id}",
	"POST /v1/jobs",
	"POST /v1/mssql/patches",  // the handler checks the role (docs/mssql-patch.md 5.2)
	"POST /v1/mssql/installs", // same (docs/mssql-install.md 5)
	"POST /v1/jobs/{id}/cancel",
	"POST /v1/changes",
	"GET /v1/changes",
	"GET /v1/changes/{id}",
	"POST /v1/changes/{id}/cancel",
	"POST /v1/rollouts",
	"GET /v1/rollouts",
	"GET /v1/rollouts/{id}",
	"POST /v1/rollouts/{id}/cancel",
	"PUT /v1/agents/{host}/maintenance",
	"GET /v1/agents/{host}/maintenance",
	"GET /v1/agents/{host}/versions",
	"PUT /v1/agents/{host}/auto-upgrade",
	"GET /v1/auto-upgrade",
	"GET /v1/recommendations",
	"PUT /v1/recommendations",
	"DELETE /v1/recommendations/{program}/{repo}",
	"GET /v1/backups",
	"GET /v1/backups/{id}",
	"DELETE /v1/backups/{id}",
	"POST /v1/backups/{id}/copy",
	"GET /v1/storages",
	"GET /v1/storages/usage",
	"PUT /v1/storages",
	"DELETE /v1/storages/{name}",
	"POST /v1/restores/plan",
	"GET /v1/mask-sets",
	"GET /v1/mask-sets/{name}",
	"PUT /v1/mask-sets/{name}",    // the handler checks the role: admin for prod rules (docs/masking.md 5)
	"DELETE /v1/mask-sets/{name}", // same
	"GET /v1/pitr",
	"GET /v1/backup-policies",
	"GET /v1/backup-policies/effective",
	"PUT /v1/backup-policies",
	"DELETE /v1/backup-policies",
	"GET /v1/schedules",
	"GET /v1/schedules/{key}",
	"POST /v1/schedules",
	"POST /v1/schedules/{key}/enable",
	"POST /v1/schedules/{key}/disable",
	"GET /v1/config/history",
	"GET /v1/config/show",
	"GET /v1/config/diff",
	"GET /v1/conf-policies",
	"PUT /v1/conf-policies",
	"POST /v1/conf-policies/apply",
	"GET /v1/conf/files",
	"GET /v1/conf/backups",
	"POST /v1/conf/backups",
	"GET /v1/conf/backups/{id}",
	"DELETE /v1/conf/backups/{id}",
	"POST /v1/conf/restores",
	"GET /v1/audit",
	"GET /v1/alerts",
	"GET /v1/alerts/{id}/summaries",
	"GET /v1/alerts/kinds",
	"GET /v1/alerts/rules",
	"PUT /v1/alerts/rules",    // the handler checks the role: operator of the env (DESIGN 9.7)
	"DELETE /v1/alerts/rules", // same
	"GET /v1/logs/search",
	"GET /v1/logs/slow",
	"GET /v1/logs/queries",
	"GET /v1/logs/changes",
	"GET /v1/logs/volume",
	"GET /v1/logs/storage",
	"GET /v1/log-status",
	"GET /v1/log-policies",
	"PUT /v1/log-policies/{host}",
	"GET /v1/log-sources",
	"GET /v1/log-sources/{name}",
	"PUT /v1/log-sources/{name}",        // the handler checks the role: admin (docs/log-collection.md 9 ②)
	"DELETE /v1/log-sources/{name}",     // same
	"POST /v1/log-sources/{name}/check", // same; a log_source_check job, sends nothing
	"POST /v1/log-sources/browse",       // same; a log_source_browse job, lists names only
	"GET /v1/log-host-map",
	"GET /v1/log-collector",
	"GET /v1/compat",
	"GET /v1/system",
}

// webState is the web UI's runtime state.
type webState struct {
	once     sync.Once
	op       http.Handler // the operator API, for pages that read through it
	pages    map[string]*template.Template
	asset    string // hash of the static files, appended to their URLs
	proxies  []*net.IPNet
	limiter  ipLimiter
	pwSlots  chan struct{}
	dummy    string // hash checked for unknown users so they take as long as known ones
	dummyErr error
}

// WebTLSConfig returns the web listener's TLS config: the company certificate when
// web.cert_file is set, otherwise one from the internal CA (3.1).
func (s *Server) WebTLSConfig() (*tls.Config, error) {
	var cert tls.Certificate
	var err error
	if s.cfg.Web.CertFile != "" {
		cert, err = tls.LoadX509KeyPair(s.cfg.Web.CertFile, s.cfg.Web.KeyFile)
	} else {
		cert, err = s.ca.ServerCert(s.cfg.Web.Names(s.cfg.ServerNames), 365*24*time.Hour)
	}
	if err != nil {
		return nil, fmt.Errorf("web certificate: %w", err)
	}
	s.system.webCert.Store(certNotAfter(cert))
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// ServeWeb serves the web UI on ln until ctx is canceled.
func (s *Server) ServeWeb(ctx context.Context, ln net.Listener) {
	h, err := s.WebHandler()
	if err != nil {
		s.log.Error("web UI disabled", "err", err)
		ln.Close()
		return
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute,
		IdleTimeout: 2 * time.Minute, ErrorLog: nil}
	go func() {
		t := time.NewTicker(webCleanupEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(sctx)
				return
			case <-t.C:
				now := s.now()
				idleBefore := now.Add(-s.cfg.Web.SessionMax.D()) // no idle limit: only the lifetime ends sessions
				if idle := s.cfg.Web.SessionIdle.D(); idle > 0 {
					idleBefore = now.Add(-idle)
				}
				if n, err := s.store.DeleteExpiredWebSessions(ctx, now, idleBefore); err != nil {
					s.log.Warn("web session cleanup", "err", err)
				} else if n > 0 {
					s.log.Debug("web sessions expired", "n", n)
				}
				s.web.limiter.sweep(now)
			}
		}
	}()
	s.log.Info("web UI listening", "addr", ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.log.Error("web listener stopped", "err", err)
	}
}

// WebHandler is the web listener's handler.
func (s *Server) WebHandler() (http.Handler, error) {
	if err := s.initWeb(); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	static := http.FileServerFS(web.Static())
	mux.Handle("GET /static/", http.StripPrefix("/static/", static))

	mux.HandleFunc("GET /auth/login", s.handleLoginPage)
	mux.HandleFunc("POST /auth/login", s.handleLogin)
	mux.HandleFunc("GET /auth/totp", s.partialStep(s.handleTOTPPage))
	mux.HandleFunc("POST /auth/totp", s.partialStep(s.handleTOTP))
	mux.HandleFunc("GET /auth/enroll", s.partialStep(s.handleTOTPEnrollPage))
	mux.HandleFunc("POST /auth/enroll", s.partialStep(s.handleTOTPEnroll))
	mux.HandleFunc("GET /auth/password", s.anyStep(s.handlePasswordPage))
	mux.HandleFunc("POST /auth/password", s.anyStep(s.handlePassword))
	mux.Handle("POST /auth/logout", s.requireWeb(false, http.HandlerFunc(s.handleLogout)))

	op := s.operatorMux()
	apiMux := http.NewServeMux()
	for _, p := range webAPI {
		method, path, _ := strings.Cut(p, " ")
		var h http.Handler = op
		if p == "POST /v1/jobs" {
			h = webJobTypeFilter(op, webJobTypes, func(b []byte) (string, error) {
				var req api.CreateJobRequest
				err := json.Unmarshal(b, &req)
				return req.Type, err
			})
		}
		if p == "POST /v1/schedules" {
			h = webJobTypeFilter(op, webScheduleTypes, func(b []byte) (string, error) {
				var req api.CreateScheduleRequest
				err := json.Unmarshal(b, &req)
				return req.JobType, err
			})
		}
		apiMux.Handle(method+" /api"+path, http.StripPrefix("/api", h))
	}
	mux.Handle("/api/", s.requireWeb(true, apiMux))

	s.webPages(mux)
	return s.webHeaders(mux), nil
}

func (s *Server) initWeb() error {
	s.web.once.Do(func() {
		s.web.op = s.operatorMux()
		s.web.pwSlots = make(chan struct{}, webPasswordSlots)
		s.web.limiter = ipLimiter{m: map[string]*ipWindow{}}
		for _, p := range s.cfg.Web.TrustedProxies {
			if !strings.Contains(p, "/") {
				if strings.Contains(p, ":") {
					p += "/128"
				} else {
					p += "/32"
				}
			}
			if _, n, err := net.ParseCIDR(p); err == nil {
				s.web.proxies = append(s.web.proxies, n)
			}
		}
		s.web.asset, s.web.dummyErr = staticHash()
		if s.web.dummyErr != nil {
			return
		}
		s.web.pages, s.web.dummyErr = parsePages()
		if s.web.dummyErr != nil {
			return
		}
		s.web.dummy, s.web.dummyErr = webauthHash("dba-agent unknown user placeholder")
	})
	return s.web.dummyErr
}

// parsePages parses each page with the shared layout.
func parsePages() (map[string]*template.Template, error) {
	files, err := fs.Glob(web.Templates(), "templates/*.html")
	if err != nil {
		return nil, err
	}
	out := map[string]*template.Template{}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(f, "templates/"), ".html")
		if name == "layout" {
			continue
		}
		t, err := template.New(name).Funcs(templateFuncs).ParseFS(web.Templates(), "templates/layout.html", f)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", name, err)
		}
		out[name] = t
	}
	return out, nil
}

func staticHash() (string, error) {
	h := sha256.New()
	err := fs.WalkDir(web.Static(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(web.Static(), p)
		if err != nil {
			return err
		}
		h.Write([]byte(p))
		h.Write(b)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12], err
}

// webHeaders sets the security headers (9) and the audit origin of every request.
func (s *Server) webHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: under no-referrer browsers send "Origin: null" on the
		// page's own form posts, which sameOrigin must refuse
		h.Set("Referrer-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "public, max-age=86400")
		} else {
			h.Set("Cache-Control", "no-store")
		}
		ctx := withAuditVia(r.Context(), auditVia{Via: "web", IP: s.clientIP(r)})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// clientIP is the peer address, or the X-Forwarded-For entry a trusted proxy added.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !s.trustedProxy(host) {
		return host
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := strings.TrimSpace(parts[i])
		if net.ParseIP(ip) == nil {
			break
		}
		if !s.trustedProxy(ip) {
			return ip
		}
	}
	return host
}

func (s *Server) trustedProxy(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range s.web.proxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// webJobTypeFilter refuses job types the web UI does not create (5.1).
func webJobTypeFilter(next http.Handler, allowed map[string]bool, typeOf func([]byte) (string, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeErr(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		t, err := typeOf(b)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if !allowed[t] {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("job type %q is not available on the web; use dbactl", t))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		next.ServeHTTP(w, r)
	})
}

// ---------- sessions ----------

type webSessCtxKey struct{}

func webSessFrom(r *http.Request) store.WebSession {
	v, _ := r.Context().Value(webSessCtxKey{}).(store.WebSession)
	return v
}

// newToken returns 32 random bytes, base64url without padding (43 characters).
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := randRead(b); err != nil {
		return "", err
	}
	return b64.EncodeToString(b), nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// startSession creates a session and sets its cookie.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, user, stage string) (store.WebSession, error) {
	raw, err := newToken()
	if err != nil {
		return store.WebSession{}, err
	}
	csrf, err := newToken()
	if err != nil {
		return store.WebSession{}, err
	}
	now := s.now()
	exp := now.Add(s.cfg.Web.SessionMax.D())
	if stage == store.SessionPartial {
		exp = now.Add(webPartialTTL)
	}
	sess := store.WebSession{IDHash: hashToken(raw), User: user, Stage: stage, CSRF: csrf, CreatedAt: now,
		LastSeen: now, ExpiresAt: exp, IP: s.clientIP(r), UserAgent: r.UserAgent()}
	if err := s.store.CreateWebSession(r.Context(), sess); err != nil {
		return store.WebSession{}, err
	}
	http.SetCookie(w, &http.Cookie{Name: webCookie, Value: raw, Path: "/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteStrictMode})
	return sess, nil
}

func clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: webCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true,
		SameSite: http.SameSiteStrictMode})
}

// session returns the request's live session. Expired ones are deleted.
func (s *Server) session(r *http.Request) (store.WebSession, bool) {
	c, err := r.Cookie(webCookie)
	if err != nil || c.Value == "" || len(c.Value) > 64 {
		return store.WebSession{}, false
	}
	sess, err := s.store.GetWebSession(r.Context(), hashToken(c.Value))
	if err != nil {
		return store.WebSession{}, false
	}
	now := s.now()
	idle := s.cfg.Web.SessionIdle.D()
	if !now.Before(sess.ExpiresAt) || (idle > 0 && sess.Stage == store.SessionFull && now.Sub(sess.LastSeen) > idle) {
		_ = s.store.DeleteWebSession(r.Context(), sess.IDHash)
		return store.WebSession{}, false
	}
	return sess, true
}

// sameOrigin checks the Origin header of a state-changing request (9).
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	return o != "" && o == "https://"+r.Host
}

func csrfOK(r *http.Request, sess store.WebSession) bool {
	t := r.Header.Get("X-CSRF-Token")
	if t == "" {
		t = r.PostFormValue("csrf")
	}
	return t != "" && subtle.ConstantTimeCompare([]byte(t), []byte(sess.CSRF)) == 1
}

func safeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// requireWeb admits requests with a full session; it identifies the operator like
// requireOperator does for the unix socket. api selects JSON errors instead of redirects.
func (s *Server) requireWeb(api bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deny := func(code int, msg string) {
			if api {
				writeErr(w, code, msg)
				return
			}
			if code == http.StatusUnauthorized {
				http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
				return
			}
			http.Error(w, msg, code)
		}
		sess, ok := s.session(r)
		if !ok || sess.Stage != store.SessionFull {
			if !ok {
				clearCookie(w)
			} // a partial session keeps its cookie: the login is still in progress
			deny(http.StatusUnauthorized, "login required")
			return
		}
		if !safeMethod(r.Method) && (!sameOrigin(r) || !csrfOK(r, sess)) {
			deny(http.StatusForbidden, "CSRF check failed; reload the page")
			return
		}
		ctx := r.Context()
		u, err := s.store.GetWebUser(ctx, sess.User)
		if err != nil || u.Disabled {
			_, _ = s.store.DeleteWebSessions(ctx, sess.User)
			clearCookie(w)
			deny(http.StatusUnauthorized, "login required")
			return
		}
		roles, err := s.store.ListUserRoles(ctx, sess.User)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		if len(roles) == 0 { // every role removed: the account no longer works (4.5)
			_, _ = s.store.DeleteWebSessions(ctx, sess.User)
			clearCookie(w)
			deny(http.StatusForbidden, sess.User+" has no role")
			return
		}
		// polling (X-Background) does not extend the idle limit (4.5, 10)
		if now := s.now(); r.Header.Get("X-Background") == "" && now.Sub(sess.LastSeen) >= webTouchEvery {
			if err := s.store.TouchWebSession(ctx, sess.IDHash, now); err == nil {
				sess.LastSeen = now
			}
		}
		r = withOperator(r, operator{User: sess.User, Roles: roles})
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), webSessCtxKey{}, sess)))
	})
}

// ---------- login rate limit per IP (4.6) ----------

type ipWindow struct {
	start time.Time
	n     int
}

type ipLimiter struct {
	mu sync.Mutex
	m  map[string]*ipWindow
}

func (l *ipLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.m[ip]
	if w == nil || now.Sub(w.start) >= time.Minute {
		w = &ipWindow{start: now}
		l.m[ip] = w
	}
	w.n++
	return w.n <= webIPAttempts
}

func (l *ipLimiter) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip, w := range l.m {
		if now.Sub(w.start) >= time.Minute {
			delete(l.m, ip)
		}
	}
}

// engineName is how the screens name an engine: the mssql engine shows as sqlserver. The value in
// URLs, forms, the API and dbactl stays the engine identifier.
func engineName(e string) string {
	if e == api.EngineMSSQL {
		return "sqlserver"
	}
	return e
}

// pkgName is how the screens name a package installed from repo: percona-xtrabackup is
// xtrabackup84 or xtrabackup97 (the repository: every major has the same rpm name), with no
// repository known xtrabackup; an engine as engineName. URLs, forms and the API keep the rpm name.
func pkgName(name, repo string) string {
	if t, ok := catalog.ToolByPackage(name); ok && t.EngineMajor {
		if repo == "" || catalog.Package(repo) != name {
			return catalog.Family(t.Repo)
		}
		return catalog.DisplayName(name, repo)
	}
	return engineName(name)
}

// pkgLabel names a package over hosts: the majors installed (xtrabackup84 · xtrabackup97), else
// pkgName with no repository.
func pkgLabel(name string, installed []string) string {
	t, ok := catalog.ToolByPackage(name)
	if !ok || !t.EngineMajor {
		return engineName(name)
	}
	seen := map[string]bool{}
	var out []string
	for _, evr := range installed {
		if r := catalog.RepoForVersion(name, shortEVR(evr)); r != "" && !seen[r] {
			seen[r] = true
			out = append(out, pkgName(name, r))
		}
	}
	if len(out) == 0 {
		return pkgName(name, "")
	}
	sort.Strings(out)
	return strings.Join(out, " · ")
}

// ---------- rendering ----------

var templateFuncs = template.FuncMap{
	"since":      func(t time.Time) string { return humanSince(time.Since(t)) },
	"when":       whenKST,
	"at":         atKST,
	"eng":        engineName,
	"pkgName":    pkgName,
	"scripts":    func() []string { return web.Scripts },
	"diskpct":    diskPct,
	"join":       func(xs []string, sep string) string { return strings.Join(xs, sep) },
	"utc":        func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") },
	"kst":        func(t time.Time) string { return t.In(kstZone).Format("2006-01-02 15:04:05") },
	"dur":        func(a, b time.Time) string { return longDur(b.Sub(a)) },
	"bytes":      humanBytes,
	"bars":       barsSVG,
	"ubytes":     func(n uint64) string { return humanBytes(int64(n)) },
	"dailyRows":  dailyRows,
	"logWhere":   logWhere,
	"logEvery":   logEvery,
	"pair":       func(a, b any) []any { return []any{a, b} },
	"list":       func(v ...int) []int { return v },
	"actionKo":   change.ActionKo,
	"changeKo":   changeKo,
	"rolloutKo":  rolloutKo,
	"jobKo":      jobKo,
	"findingKo":  func(level string) struct{ Text, Class string } { return findingKo[level] },
	"backupKo":   backupKo,
	"copyName":   func(c api.ManifestCopy) string { return copyLabel(c) },
	"stateClass": stateClass,
	"ver":        verChip,
	"verTo":      verToChip,
	"verText":    verText,
	"shortEVR":   shortEVR,
	"pkgURL":     packageURL,
	"short": func(s string, n int) string {
		if len(s) > n {
			return s[:n]
		}
		return s
	},
	"ptime": func(t *time.Time) time.Time {
		if t == nil {
			return time.Time{}
		}
		return *t
	},
}

// atKST is whenKST with how long ago or how long to go: "오늘 10:24 (3분 전)", "내일 03:00 (16시간 후)", "—" when unset.
func atKST(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	if d < -time.Minute { // a time to come: the next run, not before
		return whenKST(t) + " (" + strings.Replace(humanSince(-d), " 전", " 후", 1) + ")"
	}
	return whenKST(t) + " (" + humanSince(d) + ")"
}

// whenKST is a short KST time: 오늘 03:00, 어제 03:00, 내일 03:00, 12-08 03:00, 2025-12-08.
func whenKST(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	k := t.In(kstZone)
	now := time.Now().In(kstZone)
	y1, m1, d1 := k.Date()
	y2, m2, d2 := now.Date()
	switch {
	case y1 == y2 && m1 == m2 && d1 == d2:
		return "오늘 " + k.Format("15:04")
	case k.Add(24*time.Hour).Format("20060102") == now.Format("20060102"):
		return "어제 " + k.Format("15:04")
	case k.Add(-24*time.Hour).Format("20060102") == now.Format("20060102"):
		return "내일 " + k.Format("15:04")
	case y1 == y2:
		return k.Format("01-02 15:04")
	}
	return k.Format("2006-01-02")
}

func longDur(d time.Duration) string {
	if d < 0 {
		return "—"
	}
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%d시간 %d분", h, m)
	case h > 0:
		return fmt.Sprintf("%d시간", h)
	case m > 0 && d < 10*time.Minute && s > 0:
		return fmt.Sprintf("%d분 %d초", m, s)
	case m > 0:
		return fmt.Sprintf("%d분", m)
	}
	return fmt.Sprintf("%d초", s)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanSince(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "방금"
	case d < time.Hour:
		return fmt.Sprintf("%d분 전", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d시간 전", int(d.Hours()))
	default:
		return fmt.Sprintf("%d일 전", int(d.Hours()/24))
	}
}

func (s *Server) render(w http.ResponseWriter, status int, layout, name string, data any) {
	t := s.web.pages[name]
	if t == nil {
		http.Error(w, "no page "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, layout, data); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "page error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// roleSummary is "prod admin · dev operator", shown in the header.
func roleSummary(roles []api.UserRole) string {
	var parts []string
	for _, e := range allEnvs {
		if r := policy.RoleIn(roles, e); r != "" {
			parts = append(parts, string(e)+" "+string(r))
		}
	}
	return strings.Join(parts, " · ")
}
