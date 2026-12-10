package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/webauth"
)

// The login flow (docs/webui.md 4.2): ID and password give a 5-minute partial session that
// can only change a temporary password, register an OTP app, or enter a TOTP code.

var (
	b64      = base64.RawURLEncoding
	randRead = rand.Read
)

func webauthHash(pw string) (string, error) { return webauth.HashPassword(pw) }

const msgBadLogin = "ID 또는 비밀번호가 맞지 않습니다."

// authPage is the data of the login pages.
type authPage struct {
	Asset, CSRF, User, Error, Notice string
	Form                             map[string]string
	Temp                             bool
	QR                               template.URL
	Secret, Enroll                   string
}

func (s *Server) authPage(sess store.WebSession) authPage {
	return authPage{Asset: s.web.asset, CSRF: sess.CSRF, User: sess.User}
}

// checkPassword runs argon2id in one of the limited slots.
func (s *Server) checkPassword(ctx context.Context, hash, pw string) (bool, error) {
	select {
	case s.web.pwSlots <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-s.web.pwSlots }()
	return webauth.VerifyPassword(hash, pw)
}

// nextStep is where a partial session goes after the password (4.2).
func nextStep(u store.WebUser) string {
	switch {
	case u.MustChangePassword:
		return "/auth/password"
	case !u.Enrolled():
		return "/auth/enroll"
	default:
		return "/auth/totp"
	}
}

func redirect(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if sess, ok := s.session(r); ok && sess.Stage == store.SessionFull {
		redirect(w, r, "/")
		return
	}
	p := authPage{Asset: s.web.asset}
	switch r.URL.Query().Get("m") {
	case "changed":
		p.Notice = "비밀번호를 바꿨습니다. 새 비밀번호로 로그인하세요."
	case "bye":
		p.Notice = "로그아웃했습니다."
	case "expired":
		p.Error = "시간이 지나 처음부터 다시 로그인합니다."
	}
	s.render(w, http.StatusOK, "auth", "login", p)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	user := strings.TrimSpace(r.PostFormValue("user"))
	pw := r.PostFormValue("password")
	p := authPage{Asset: s.web.asset, Form: map[string]string{"user": user}}
	fail := func(status int, msg string) {
		p.Error = msg
		s.render(w, status, "auth", "login", p)
	}
	now := s.now()
	ip := s.clientIP(r)
	if !s.web.limiter.allow(ip, now) {
		fail(http.StatusTooManyRequests, "로그인 시도가 너무 많습니다. 1분 뒤에 다시 시도하세요.")
		return
	}
	if user == "" || pw == "" || len(user) > 64 || len(pw) > 1024 {
		fail(http.StatusUnauthorized, msgBadLogin)
		return
	}
	u, err := s.store.GetWebUser(ctx, user)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("web login", "err", err)
		fail(http.StatusInternalServerError, "일시적인 오류입니다. 잠시 뒤에 다시 시도하세요.")
		return
	}
	known := err == nil && !u.Disabled
	hash := s.web.dummy
	if known {
		hash = u.PasswordHash
	}
	ok, err := s.checkPassword(ctx, hash, pw) // unknown users take as long as known ones
	if err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("web login password check", "user", user, "err", err)
	}
	ok = ok && known
	if known && u.Locked(now) {
		// only someone who knows the password learns that the account is locked
		msg := msgBadLogin
		if ok {
			msg = "계정이 잠겨 있습니다. " + u.LockedUntil.Local().Format("15:04") + " 이후에 다시 시도하거나 admin에게 reset을 요청하세요."
		}
		s.audit(ctx, user, "web.login_failed", user, "", map[string]any{"stage": "password", "reason": "locked"})
		fail(http.StatusUnauthorized, msg)
		return
	}
	if !ok {
		if known {
			if locked := s.loginFailed(ctx, u, "password"); locked {
				fail(http.StatusUnauthorized, "5회 실패해 15분 동안 잠겼습니다.")
				return
			}
		} else {
			s.audit(ctx, truncateActor(user), "web.login_failed", truncateActor(user), "", map[string]any{"stage": "password"})
		}
		fail(http.StatusUnauthorized, msgBadLogin)
		return
	}
	if _, err := s.startSession(w, r, u.User, store.SessionPartial); err != nil {
		s.log.Error("web session", "err", err)
		fail(http.StatusInternalServerError, "일시적인 오류입니다. 잠시 뒤에 다시 시도하세요.")
		return
	}
	redirect(w, r, nextStep(u))
}

func truncateActor(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

// loginFailed counts a failure and reports whether it locked the account (4.6).
func (s *Server) loginFailed(ctx context.Context, u store.WebUser, stage string) bool {
	now := s.now()
	nu, err := s.store.WebLoginFailed(ctx, u.User, now, webMaxFailures, webLockFor)
	if err != nil {
		s.log.Error("web login failure count", "user", u.User, "err", err)
		return false
	}
	s.audit(ctx, u.User, "web.login_failed", u.User, "", map[string]any{"stage": stage})
	if !nu.Locked(now) || u.Locked(now) {
		return false
	}
	_, _ = s.store.DeleteWebSessions(ctx, u.User)
	s.audit(ctx, u.User, "web.lock", u.User, "", map[string]any{"until": nu.LockedUntil.UTC().Format(time.RFC3339)})
	if roles, err := s.store.ListUserRoles(ctx, u.User); err == nil && policy.RoleIn(roles, api.EnvProd) != "" {
		ip := ""
		if v, ok := ctx.Value(auditViaKey{}).(auditVia); ok {
			ip = v.IP
		}
		s.alerts.Notify(notify.Event{Env: api.EnvProd, Severity: notify.Warning,
			Text: "web login locked for 15m after 5 failures: " + u.User + " (from " + ip + ")"})
	}
	return true
}

// stepHandler handles a login step with its session and account.
type stepHandler func(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser)

// partialStep admits partial sessions only (TOTP entry and OTP registration).
func (s *Server) partialStep(h stepHandler) http.HandlerFunc {
	return s.step(false, h)
}

// anyStep also admits full sessions (password change from the app).
func (s *Server) anyStep(h stepHandler) http.HandlerFunc {
	return s.step(true, h)
}

func (s *Server) step(full bool, h stepHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.session(r)
		if !ok || (sess.Stage != store.SessionPartial && !(full && sess.Stage == store.SessionFull)) {
			clearCookie(w)
			redirect(w, r, "/auth/login?m=expired")
			return
		}
		if !safeMethod(r.Method) {
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			if !sameOrigin(r) || !csrfOK(r, sess) {
				http.Error(w, "CSRF check failed; reload the page", http.StatusForbidden)
				return
			}
		}
		u, err := s.store.GetWebUser(r.Context(), sess.User)
		if err != nil || u.Disabled || u.Locked(s.now()) {
			_ = s.store.DeleteWebSession(r.Context(), sess.IDHash)
			clearCookie(w)
			redirect(w, r, "/auth/login")
			return
		}
		h(w, r, sess, u)
	}
}

// finishLogin swaps the partial session for a full one.
func (s *Server) finishLogin(w http.ResponseWriter, r *http.Request, partial store.WebSession) {
	ctx := r.Context()
	_ = s.store.DeleteWebSession(ctx, partial.IDHash)
	if _, err := s.startSession(w, r, partial.User, store.SessionFull); err != nil {
		s.log.Error("web session", "err", err)
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	s.audit(ctx, partial.User, "web.login", partial.User, "", map[string]any{"user_agent": truncate(r.UserAgent(), 200)})
	redirect(w, r, "/")
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------- TOTP ----------

func (s *Server) handleTOTPPage(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser) {
	if to := nextStep(u); to != "/auth/totp" {
		redirect(w, r, to)
		return
	}
	s.render(w, http.StatusOK, "auth", "totp", s.authPage(sess))
}

func (s *Server) handleTOTP(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser) {
	if to := nextStep(u); to != "/auth/totp" {
		redirect(w, r, to)
		return
	}
	ctx := r.Context()
	rec := store.TOTPRecord(u)
	secret, err := s.vault.Open(rec.KeyID, secretAAD(rec.AgentID, rec.Name, rec.Version), rec.WrappedDEK, rec.Ciphertext)
	if err != nil {
		s.log.Error("web totp secret", "user", u.User, "err", err)
		http.Error(w, "cannot read the OTP secret", http.StatusInternalServerError)
		return
	}
	now := s.now()
	step, ok := webauth.Verify(secret, r.PostFormValue("code"), now, u.TOTPLastStep)
	if ok {
		err = s.store.WebLoginSucceeded(ctx, u.User, step, now)
		ok = err == nil // ErrConflict: the step was used meanwhile
	}
	if !ok {
		s.totpFailed(w, r, sess, u, "totp", "totp", authPage{})
		return
	}
	s.finishLogin(w, r, sess)
}

// totpFailed counts a wrong code and shows the page again, or the login page once locked.
func (s *Server) totpFailed(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser, stage, page string, p authPage) {
	if s.loginFailed(r.Context(), u, stage) {
		clearCookie(w)
		s.render(w, http.StatusUnauthorized, "auth", "login",
			authPage{Asset: s.web.asset, Error: "5회 실패해 15분 동안 잠겼습니다."})
		return
	}
	base := s.authPage(sess)
	p.Asset, p.CSRF, p.User = base.Asset, base.CSRF, base.User
	p.Error = "코드가 맞지 않습니다. 앱에 지금 나온 6자리를 입력하세요."
	s.render(w, http.StatusUnauthorized, "auth", page, p)
}

// enrollToken carries the sealed new secret between the QR page and its confirmation, so
// nothing is stored until the user proves the app has it.
type enrollToken struct {
	K string `json:"k"`
	W []byte `json:"w"`
	C []byte `json:"c"`
}

func enrollAAD(sess store.WebSession) []byte {
	return []byte("web-enroll\x00" + sess.User + "\x00" + sess.IDHash)
}

func (s *Server) handleTOTPEnrollPage(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser) {
	if to := nextStep(u); to != "/auth/enroll" {
		redirect(w, r, to)
		return
	}
	secret, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "random source failed", http.StatusInternalServerError)
		return
	}
	k, wr, c, err := s.vault.Seal(enrollAAD(sess), secret)
	if err != nil {
		http.Error(w, "vault error", http.StatusInternalServerError)
		return
	}
	b, _ := json.Marshal(enrollToken{K: k, W: wr, C: c})
	p, err := s.enrollPage(sess, secret, b64.EncodeToString(b))
	if err != nil {
		http.Error(w, "QR error", http.StatusInternalServerError)
		return
	}
	s.render(w, http.StatusOK, "auth", "enroll", p)
}

func (s *Server) enrollPage(sess store.WebSession, secret []byte, token string) (authPage, error) {
	svg, err := webauth.QRSVG(webauth.URI("dba-agent", sess.User, secret))
	if err != nil {
		return authPage{}, err
	}
	p := s.authPage(sess)
	// built here from our own SVG, so it is safe as a URL
	p.QR = template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg)))
	p.Secret = webauth.EncodeSecret(secret)
	p.Enroll = token
	return p, nil
}

func (s *Server) handleTOTPEnroll(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser) {
	if to := nextStep(u); to != "/auth/enroll" {
		redirect(w, r, to)
		return
	}
	ctx := r.Context()
	token := r.PostFormValue("enroll")
	var t enrollToken
	raw, err := b64.DecodeString(token)
	if err == nil {
		err = json.Unmarshal(raw, &t)
	}
	var secret []byte
	if err == nil {
		secret, err = s.vault.Open(t.K, enrollAAD(sess), t.W, t.C)
	}
	if err != nil {
		redirect(w, r, "/auth/enroll") // stale or tampered: start over with a new secret
		return
	}
	now := s.now()
	step, ok := webauth.Verify(secret, r.PostFormValue("code"), now, 0)
	if !ok {
		p, err := s.enrollPage(sess, secret, token)
		if err != nil {
			http.Error(w, "QR error", http.StatusInternalServerError)
			return
		}
		s.totpFailed(w, r, sess, u, "totp_enroll", "enroll", p)
		return
	}
	rec := store.TOTPRecord(store.WebUser{User: u.User})
	k, wr, c, err := s.vault.Seal(secretAAD(rec.AgentID, rec.Name, rec.Version), secret)
	if err == nil {
		err = s.store.SetWebTOTP(ctx, u.User, k, wr, c, now)
	}
	if err == nil {
		err = s.store.WebLoginSucceeded(ctx, u.User, step, now)
	}
	if err != nil {
		s.log.Error("web totp enroll", "user", u.User, "err", err)
		http.Error(w, "cannot save the OTP secret", http.StatusInternalServerError)
		return
	}
	s.audit(ctx, u.User, "web.totp_enroll", u.User, "", nil)
	s.finishLogin(w, r, sess)
}

// ---------- password ----------

func (s *Server) handlePasswordPage(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser) {
	if sess.Stage == store.SessionPartial && !u.MustChangePassword {
		redirect(w, r, nextStep(u))
		return
	}
	p := s.authPage(sess)
	p.Temp = sess.Stage == store.SessionPartial
	s.render(w, http.StatusOK, "auth", "password", p)
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request, sess store.WebSession, u store.WebUser) {
	temp := sess.Stage == store.SessionPartial
	if temp && !u.MustChangePassword {
		redirect(w, r, nextStep(u))
		return
	}
	ctx := r.Context()
	p := s.authPage(sess)
	p.Temp = temp
	fail := func(msg string) {
		p.Error = msg
		s.render(w, http.StatusBadRequest, "auth", "password", p)
	}
	newPW, confirm := r.PostFormValue("new"), r.PostFormValue("confirm")
	if !temp {
		ok, _ := s.checkPassword(ctx, u.PasswordHash, r.PostFormValue("current"))
		if !ok {
			if s.loginFailed(ctx, u, "password_change") {
				clearCookie(w)
				redirect(w, r, "/auth/login")
				return
			}
			fail("현재 비밀번호가 맞지 않습니다.")
			return
		}
	}
	if newPW != confirm {
		fail("새 비밀번호 두 칸이 서로 다릅니다.")
		return
	}
	if err := webauth.CheckPassword(u.User, newPW); err != nil {
		fail(passwordRuleMsg(err))
		return
	}
	if same, _ := s.checkPassword(ctx, u.PasswordHash, newPW); same {
		fail("지금 비밀번호와 다른 비밀번호를 정하세요.")
		return
	}
	hash, err := webauth.HashPassword(newPW)
	if err == nil {
		err = s.store.SetWebPassword(ctx, u.User, hash, false, s.now())
	}
	if err != nil {
		s.log.Error("web password", "user", u.User, "err", err)
		http.Error(w, "cannot save the password", http.StatusInternalServerError)
		return
	}
	n, _ := s.store.DeleteWebSessions(ctx, u.User)
	s.audit(ctx, u.User, "web.password", u.User, "", map[string]any{"sessions_ended": n, "temporary": temp})
	if !temp {
		clearCookie(w)
		redirect(w, r, "/auth/login?m=changed")
		return
	}
	// first login: carry on to OTP with a fresh partial session
	u.MustChangePassword = false
	if _, err := s.startSession(w, r, u.User, store.SessionPartial); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	redirect(w, r, nextStep(u))
}

func passwordRuleMsg(err error) string {
	switch {
	case errors.Is(err, webauth.ErrPasswordShort):
		return "12자 이상이어야 합니다."
	case errors.Is(err, webauth.ErrPasswordHasUser):
		return "ID를 포함하지 않아야 합니다."
	}
	return err.Error()
}

// ---------- logout ----------

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := webSessFrom(r)
	_ = s.store.DeleteWebSession(r.Context(), sess.IDHash)
	s.audit(r.Context(), sess.User, "web.logout", sess.User, "", nil)
	clearCookie(w)
	redirect(w, r, "/auth/login?m=bye")
}
