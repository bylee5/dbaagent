package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Backup policies (DESIGN 4, D5): the controller stores them, agents fetch the one that applies
// to them and run it on their own schedule; retention (D9) reads the same policy.

var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)

// effectivePolicy is the host's override, else its env's policy, else the built-in default.
func (s *Server) effectivePolicy(ctx context.Context, env api.Env, host, engine string) (api.BackupPolicy, error) {
	for _, h := range []string{host, ""} {
		p, err := s.store.GetBackupPolicy(ctx, env, h, engine)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return p, err
		}
	}
	return api.DefaultBackupPolicy(env, engine), nil
}

func validPolicy(p api.BackupPolicy) error {
	switch {
	case !p.Env.Valid():
		return fmt.Errorf("invalid env %q", p.Env)
	case p.Engine != api.EngineMySQL && p.Engine != api.EngineMongoDB:
		return fmt.Errorf("unknown engine %q", p.Engine)
	case p.Hostname != "" && !hostnameRe.MatchString(p.Hostname):
		return fmt.Errorf("invalid hostname %q", p.Hostname)
	case p.Threads < 1 || p.Threads > 64:
		return errors.New("threads must be 1..64")
	case p.Retention.Daily < 1 || p.Retention.Weekly < 0 || p.Retention.Monthly < 0:
		return errors.New("retention: daily >= 1, weekly and monthly >= 0")
	case p.BinlogDays < 1:
		return errors.New("binlog_days must be >= 1")
	}
	if _, err := time.LoadLocation(p.TZ); err != nil || p.TZ == "" {
		return fmt.Errorf("invalid tz %q", p.TZ)
	}
	if _, err := cronParser.Parse(p.Cron); err != nil {
		return fmt.Errorf("cron %q: %v", p.Cron, err)
	}
	return nil
}

func (s *Server) handleAgentBackupPolicy(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	engine := r.URL.Query().Get("engine")
	if engine != api.EngineMySQL && engine != api.EngineMongoDB {
		writeErr(w, http.StatusBadRequest, "engine must be mysql or mongodb")
		return
	}
	p, err := s.effectivePolicy(r.Context(), a.Env, a.Hostname, engine)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleListBackupPolicies(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	env := api.Env(r.URL.Query().Get("env"))
	if env != "" && !env.Valid() {
		writeErr(w, http.StatusBadRequest, "invalid env")
		return
	}
	all, err := s.store.ListBackupPolicies(r.Context(), env)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.BackupPolicy{}
	for _, p := range all {
		if o.can(p.Env, api.RoleViewer) {
			out = append(out, p)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleEffectiveBackupPolicy shows what a host runs: GET /v1/backup-policies/effective?host=&engine=
func (s *Server) handleEffectiveBackupPolicy(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a, err := s.store.GetAgentByHostname(r.Context(), q.Get("host"))
	if err != nil || !opFrom(r).can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+q.Get("host"))
		return
	}
	engine := q.Get("engine")
	if engine == "" {
		engine = api.EngineMySQL
	}
	p, err := s.effectivePolicy(r.Context(), a.Env, a.Hostname, engine)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handlePutBackupPolicy(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var p api.BackupPolicy
	if !readJSON(w, r, &p) {
		return
	}
	if err := validPolicy(p); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !o.can(p.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s", p.Env))
		return
	}
	p.UpdatedBy, p.UpdatedAt = o.User, s.now()
	if err := s.store.PutBackupPolicy(r.Context(), p); err != nil {
		s.storeErr(w, err)
		return
	}
	target := string(p.Env)
	if p.Hostname != "" {
		target = p.Hostname
	}
	s.audit(r.Context(), o.User, "backup_policy.put", target, p.Env, map[string]any{"policy": p})
	writeJSON(w, http.StatusOK, p)
}

// handleDeleteBackupPolicy: DELETE /v1/backup-policies?env=&host=&engine= (the env's policy
// falls back to the default; a host's override falls back to the env's policy).
func (s *Server) handleDeleteBackupPolicy(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	env, host, engine := api.Env(q.Get("env")), q.Get("host"), q.Get("engine")
	if !env.Valid() || engine == "" {
		writeErr(w, http.StatusBadRequest, "env and engine are required")
		return
	}
	if !o.can(env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s", env))
		return
	}
	if err := s.store.DeleteBackupPolicy(r.Context(), env, host, engine); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "no such policy")
			return
		}
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "backup_policy.delete", string(env)+"/"+host+"/"+engine, env, nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleRunRetention runs retention now (admin in every env: it deletes across envs).
func (s *Server) handleRunRetention(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	for _, e := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
		if !o.can(e, api.RoleAdmin) {
			writeErr(w, http.StatusForbidden, "admin role required in every env")
			return
		}
	}
	st, err := s.RetentionPass(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, api.RetentionResult{At: st.At, Backups: st.Backups, BinlogObjects: st.BinlogObjects, ConfigObjects: st.ConfigObjects, Kept: st.CatalogBackups})
}
