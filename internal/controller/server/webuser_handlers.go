package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/webauth"
)

// Web accounts are managed with dbactl only (docs/webui.md 4.1). The caller must be admin in
// every env the target user has a role in, so a dev admin cannot take over a prod operator.
func (s *Server) canManageWebUser(ctx context.Context, o operator, user string) (int, error) {
	roles, err := s.store.ListUserRoles(ctx, user)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	if len(roles) == 0 {
		return http.StatusBadRequest, fmt.Errorf("%s has no role; grant one first: dbactl role set %s <env> <role>", user, user)
	}
	for _, r := range roles {
		if !o.can(r.Env, api.RoleAdmin) {
			return http.StatusForbidden, fmt.Errorf("admin role required in %s (where %s has a role)", r.Env, user)
		}
	}
	return 0, nil
}

func (s *Server) handleCreateWebUser(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.WebUserRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	if req.User == "" {
		writeErr(w, http.StatusBadRequest, "user is required")
		return
	}
	if code, err := s.canManageWebUser(ctx, o, req.User); err != nil {
		writeErr(w, code, err.Error())
		return
	}
	temp, hash, err := tempPassword(req.User)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.now()
	err = s.store.CreateWebUser(ctx, store.WebUser{User: req.User, PasswordHash: hash, MustChangePassword: true,
		CreatedBy: o.User, CreatedAt: now, UpdatedAt: now})
	if errors.Is(err, store.ErrConflict) {
		writeErr(w, http.StatusConflict, req.User+" already has a web account; use dbactl web user reset")
		return
	}
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "web.user_add", req.User, "", nil)
	writeJSON(w, http.StatusCreated, api.WebUserPassword{User: req.User, TempPassword: temp})
}

// tempPassword is the user ID itself (docs/webui.md 4.3): the first login asks for a new one.
func tempPassword(user string) (temp, hash string, err error) {
	hash, err = webauth.HashPassword(user)
	return user, hash, err
}

func (s *Server) handleListWebUsers(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminSomewhere() {
		writeErr(w, http.StatusForbidden, "admin role required")
		return
	}
	ctx := r.Context()
	users, err := s.store.ListWebUsers(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	counts, err := s.store.CountWebSessions(ctx, s.now())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.WebUser{}
	for _, u := range users {
		x := api.WebUser{User: u.User, Disabled: u.Disabled, MustChangePassword: u.MustChangePassword, Enrolled: u.Enrolled(),
			LastLoginAt: u.LastLoginAt, Sessions: counts[u.User], CreatedBy: u.CreatedBy, CreatedAt: u.CreatedAt}
		if u.Locked(s.now()) {
			x.LockedUntil = u.LockedUntil
		}
		out = append(out, x)
	}
	writeJSON(w, http.StatusOK, out)
}

func (o operator) adminSomewhere() bool {
	for _, e := range allEnvs {
		if o.can(e, api.RoleAdmin) {
			return true
		}
	}
	return false
}

// managedWebUser checks the caller may manage the {user} of the path and that it exists.
func (s *Server) managedWebUser(w http.ResponseWriter, r *http.Request) (operator, string, bool) {
	o := opFrom(r)
	user := r.PathValue("user")
	if code, err := s.canManageWebUser(r.Context(), o, user); err != nil {
		writeErr(w, code, err.Error())
		return o, "", false
	}
	if _, err := s.store.GetWebUser(r.Context(), user); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, user+" has no web account; dbactl web user add "+user)
			return o, "", false
		}
		s.storeErr(w, err)
		return o, "", false
	}
	return o, user, true
}

func (s *Server) handleResetWebUser(w http.ResponseWriter, r *http.Request) {
	o, user, ok := s.managedWebUser(w, r)
	if !ok {
		return
	}
	var req api.WebUserResetRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	temp, hash, err := tempPassword(user)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.now()
	if err := s.store.SetWebPassword(ctx, user, hash, true, now); err != nil {
		s.storeErr(w, err)
		return
	}
	if req.TOTP {
		if err := s.store.SetWebTOTP(ctx, user, "", nil, nil, now); err != nil {
			s.storeErr(w, err)
			return
		}
	}
	n, _ := s.store.DeleteWebSessions(ctx, user)
	s.audit(ctx, o.User, "web.user_reset", user, "", map[string]any{"totp": req.TOTP, "sessions_ended": n})
	writeJSON(w, http.StatusOK, api.WebUserPassword{User: user, TempPassword: temp})
}

func (s *Server) handleSetWebUserDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		o, user, ok := s.managedWebUser(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		if err := s.store.SetWebUserDisabled(ctx, user, disabled, s.now()); err != nil {
			s.storeErr(w, err)
			return
		}
		action := "web.user_enable"
		var params any
		if disabled {
			action = "web.user_disable"
			n, _ := s.store.DeleteWebSessions(ctx, user)
			params = map[string]int{"sessions_ended": n}
		}
		s.audit(ctx, o.User, action, user, "", params)
		writeJSON(w, http.StatusOK, map[string]any{"user": user, "disabled": disabled})
	}
}

// handleListAudit serves the audit log (docs/webui.md 6.7, 7). Rows of an env need the viewer
// role there. Rows without an env (logins, account changes) are shown for the caller's own
// actions, and for everyone's to an admin.
func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.AuditFilter{Actor: q.Get("actor"), Action: q.Get("action"), Target: q.Get("target"), Env: api.Env(q.Get("env"))}
	var err error
	if f.Since, err = optTime(q.Get("since")); err == nil {
		f.Until, err = optTime(q.Get("until"))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if v := q.Get("before"); v != "" {
		if f.BeforeID, err = strconv.ParseInt(v, 10, 64); err != nil {
			writeErr(w, http.StatusBadRequest, "before must be an audit id")
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		f.Limit, _ = strconv.Atoi(v)
	}
	want := f.Limit
	if want <= 0 || want > 500 {
		want = 500
	}
	admin := o.adminSomewhere()
	out := []api.AuditEntry{}
	// rows the caller may not see are skipped; read further pages until the page is full
	for len(out) < want {
		page, err := s.store.ListAudit(r.Context(), f)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		for _, e := range page {
			if e.Env != "" && !o.can(e.Env, api.RoleViewer) {
				continue
			}
			if e.Env == "" && !admin && e.Actor != o.User {
				continue
			}
			out = append(out, api.AuditEntry{ID: e.ID, Time: e.Time, Actor: e.Actor, Action: e.Action, Target: e.Target,
				Env: e.Env, Params: json.RawMessage(e.Params)})
			if len(out) == want {
				break
			}
		}
		if len(page) < auditPage(f.Limit) {
			break
		}
		f.BeforeID = page[len(page)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}

func auditPage(n int) int {
	if n <= 0 || n > 500 {
		return 500
	}
	return n
}

// optTime parses an optional RFC 3339 time.
func optTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return t, fmt.Errorf("time %q: use RFC 3339, e.g. 2026-12-10T00:00:00+09:00", v)
	}
	return t, nil
}
