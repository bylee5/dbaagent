package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// Login-failure surge alerts (docs/log-collection.md 11.4): every log.auth_fail.every the
// controller counts each server's FAILED_CONNECT rows of the last window (reader account, a
// fixed SQL template), leaves out the known failures of log_auth_exceptions, and alerts:
// warning at `warning` failures, critical at `critical`, warning when one address failed as
// `spray_users` different users. One alert per server per repeat_after; plain text.

type authFailState struct {
	mu      sync.Mutex
	alerted map[string]time.Time // env|host → last alert
	lastErr string
}

// authFailRow is one (host, user, client) count.
type authFailRow struct {
	Host   string `json:"host"`
	Engine string `json:"eng"`
	User   string `json:"user"`
	Client string `json:"client"`
	N      uint64 `json:"n"`
}

const authFailRows = 20000

func (s *Server) runAuthFail(ctx context.Context) {
	if !s.logOn() || !s.cfg.Log.AuthFail.Enabled {
		return
	}
	t := time.NewTicker(s.cfg.Log.AuthFail.Every.D())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := s.authFailPass(ctx)
		msg := ""
		if err != nil && ctx.Err() == nil {
			msg = err.Error()
		}
		s.authFail.mu.Lock()
		repeat := msg == s.authFail.lastErr
		s.authFail.lastErr = msg
		s.authFail.mu.Unlock()
		if msg != "" && !repeat {
			s.log.Info("auth fail check", "err", err)
		}
	}
}

// authFailHost is what a server's failures add up to.
type authFailHost struct {
	env     api.Env
	host    string
	engine  string
	total   uint64
	users   map[string]uint64
	clients map[string]uint64
	spray   map[string]map[string]bool // client → users
}

func (s *Server) authFailPass(ctx context.Context) error {
	cfg := s.cfg.Log.AuthFail
	now := s.now()
	exc, err := s.store.ListLogAuthExceptions(ctx)
	if err != nil {
		return err
	}
	p := map[string]string{"since": now.Add(-cfg.Window.D()).UTC().Format("2006-01-02 15:04:05.000000"), "op": logparse.OpFailedConnect}
	sql := `SELECT host, any(engine) AS eng, user, client, count() AS n FROM {db}.query_events
		WHERE ts >= {since:DateTime64(6)} AND op = {op:String} GROUP BY host, user, client LIMIT ` + strconv.Itoa(authFailRows) +
		` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
	hosts := map[string]*authFailHost{}
	for _, env := range allEnvs {
		err := s.chRows(ctx, []api.Env{env}, sql, p, func(env api.Env, line []byte) error {
			var r authFailRow
			if err := json.Unmarshal(line, &r); err != nil {
				return err
			}
			for _, e := range exc {
				if e.Matches(env, r.Host, r.User, r.Client, now) {
					return nil
				}
			}
			key := string(env) + "|" + r.Host
			h, ok := hosts[key]
			if !ok {
				h = &authFailHost{env: env, host: r.Host, engine: r.Engine, users: map[string]uint64{}, clients: map[string]uint64{},
					spray: map[string]map[string]bool{}}
				hosts[key] = h
			}
			h.total += r.N
			h.users[r.User] += r.N
			h.clients[r.Client] += r.N
			if r.Client != "" {
				if h.spray[r.Client] == nil {
					h.spray[r.Client] = map[string]bool{}
				}
				h.spray[r.Client][r.User] = true
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", env, err)
		}
	}
	keys := make([]string, 0, len(hosts))
	for k := range hosts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s.authFail.mu.Lock()
	defer s.authFail.mu.Unlock()
	if s.authFail.alerted == nil {
		s.authFail.alerted = map[string]time.Time{}
	}
	for _, k := range keys {
		h := hosts[k]
		sev, why := authFailVerdict(h, cfg.Warning, cfg.Critical, cfg.SprayUsers)
		if sev == "" {
			continue
		}
		if last, ok := s.authFail.alerted[k]; ok && now.Sub(last) < cfg.RepeatAfter.D() {
			continue
		}
		s.authFail.alerted[k] = now
		s.alertHost(h.env, h.host, sev, "로그인 실패 급증", "login failures on %s (%s): %s in the last %s. top clients: %s. top users: %s",
			h.host, h.engine, why, roundMin(cfg.Window.D()), topCounts(h.clients, 5), topCounts(h.users, 5))
	}
	return nil
}

// authFailVerdict is the severity of a server's failures and the reason, or "" for none.
func authFailVerdict(h *authFailHost, warning, critical, sprayUsers int) (notify.Severity, string) {
	switch {
	case h.total >= uint64(critical):
		return notify.Critical, fmt.Sprintf("%d failures", h.total)
	case h.total >= uint64(warning):
		return notify.Warning, fmt.Sprintf("%d failures", h.total)
	}
	var sprayers []string
	for c, us := range h.spray {
		if len(us) >= sprayUsers {
			sprayers = append(sprayers, fmt.Sprintf("%s tried %d users", c, len(us)))
		}
	}
	if len(sprayers) > 0 {
		sort.Strings(sprayers)
		return notify.Warning, strings.Join(sprayers, ", ")
	}
	return "", ""
}

// topCounts lists the n largest counts as "a 12, b 3".
func topCounts(m map[string]uint64, n int) string {
	type kv struct {
		k string
		v uint64
	}
	var l []kv
	for k, v := range m {
		if k == "" {
			k = "-"
		}
		l = append(l, kv{k, v})
	}
	sort.Slice(l, func(i, j int) bool {
		if l[i].v != l[j].v {
			return l[i].v > l[j].v
		}
		return l[i].k < l[j].k
	})
	var out []string
	for i, e := range l {
		if i == n {
			break
		}
		out = append(out, fmt.Sprintf("%s %d", e.k, e.v))
	}
	return strings.Join(out, ", ")
}

// handleListLogAuthExceptions: GET /v1/log-auth-exceptions — viewer; the envs the caller sees.
func (s *Server) handleListLogAuthExceptions(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	all, err := s.store.ListLogAuthExceptions(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.LogAuthException{}
	for _, e := range all {
		if o.can(e.Env, api.RoleViewer) {
			out = append(out, e)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAddLogAuthException: POST /v1/log-auth-exceptions — operator of the env; audited.
func (s *Server) handleAddLogAuthException(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.LogAuthExceptionRequest
	if !readJSON(w, r, &req) {
		return
	}
	e := api.LogAuthException{Env: req.Env, Host: strings.ToLower(strings.TrimSpace(req.Host)), User: strings.TrimSpace(req.User),
		Client: strings.TrimSpace(req.Client), Note: strings.TrimSpace(req.Note), UpdatedBy: o.User, UpdatedAt: s.now().UTC()}
	if !e.Env.Valid() {
		writeErr(w, http.StatusBadRequest, "env: prod, stg or dev")
		return
	}
	if !o.can(e.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(e.Env))
		return
	}
	if e.User == "" && e.Client == "" {
		writeErr(w, http.StatusBadRequest, "user or client is needed: an exception never covers every failure")
		return
	}
	for _, v := range []string{e.Host, e.User, e.Client} {
		if len(v) > 255 {
			writeErr(w, http.StatusBadRequest, "host, user and client: at most 255 characters")
			return
		}
	}
	if len(e.Note) > 500 {
		writeErr(w, http.StatusBadRequest, "note: at most 500 characters")
		return
	}
	now := s.now()
	if d, err := parseRelDuration(req.Expires); err == nil {
		e.ExpiresAt = now.Add(d).UTC()
	} else if t, err := time.Parse(time.RFC3339, req.Expires); err == nil {
		e.ExpiresAt = t.UTC()
	} else {
		writeErr(w, http.StatusBadRequest, "expires: 7d, 12h or an RFC 3339 time")
		return
	}
	if !e.ExpiresAt.After(now) || e.ExpiresAt.Sub(now) > api.LogAuthExceptionMaxDays*24*time.Hour {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("expires: in the future, at most %d days", api.LogAuthExceptionMaxDays))
		return
	}
	id, err := s.store.AddLogAuthException(r.Context(), e)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	e.ID = id
	s.audit(r.Context(), o.User, "log.auth_exception", e.Host, e.Env, map[string]any{"op": "add", "id": id, "user": e.User,
		"client": e.Client, "expires_at": e.ExpiresAt, "note": e.Note})
	writeJSON(w, http.StatusCreated, e)
}

// handleDeleteLogAuthException: DELETE /v1/log-auth-exceptions/{id} — operator of the env.
func (s *Server) handleDeleteLogAuthException(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "id: a number")
		return
	}
	all, err := s.store.ListLogAuthExceptions(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	var found *api.LogAuthException
	for i := range all {
		if all[i].ID == id {
			found = &all[i]
		}
	}
	if found == nil || !o.can(found.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no such exception")
		return
	}
	if !o.can(found.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(found.Env))
		return
	}
	if _, err := s.store.DeleteLogAuthException(r.Context(), id); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "log.auth_exception", found.Host, found.Env, map[string]any{"op": "delete", "id": id, "user": found.User, "client": found.Client})
	w.WriteHeader(http.StatusNoContent)
}

// parseRelDuration reads 7d, 12h or 30m.
func parseRelDuration(v string) (time.Duration, error) {
	m := reRelTime.FindStringSubmatch("-" + strings.TrimSpace(v))
	if m == nil {
		return 0, fmt.Errorf("duration %q", v)
	}
	n, _ := strconv.Atoi(m[1])
	unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	return time.Duration(n) * unit, nil
}
