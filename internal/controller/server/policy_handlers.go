package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Backup settings (DESIGN 4, D5; docs/backup-redesign.md 7): one per server and engine, off
// until someone turns them on. The controller stores them, agents fetch theirs and run it on
// their own schedule (automatic backups, PITR); retention (D9) reads the same settings.

var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)

// effectivePolicy is the host's settings, else the built-in default (off).
func (s *Server) effectivePolicy(ctx context.Context, env api.Env, host, engine string) (api.BackupPolicy, error) {
	p, err := s.store.GetBackupPolicy(ctx, env, host, engine)
	if errors.Is(err, store.ErrNotFound) {
		d := api.DefaultBackupPolicy(env, engine)
		d.Hostname = host
		return d, nil
	}
	return p, err
}

func validPolicy(p api.BackupPolicy) error {
	switch {
	case !p.Env.Valid():
		return fmt.Errorf("invalid env %q", p.Env)
	case !api.BackupEngine(p.Engine):
		return fmt.Errorf("unknown engine %q", p.Engine)
	case !hostnameRe.MatchString(p.Hostname):
		return fmt.Errorf("invalid hostname %q: backup settings are per server", p.Hostname)
	case p.Engine == api.EngineMSSQL && p.Method != api.MethodNative:
		return fmt.Errorf("SQL Server backups are %s (BACKUP DATABASE)", api.MethodNative)
	case p.Engine != api.EngineMSSQL && p.Method != api.MethodLogical && p.Method != api.MethodPhysical:
		return fmt.Errorf("method must be %s or %s", api.MethodLogical, api.MethodPhysical)
	case p.Method == api.MethodPhysical && p.Engine != api.EngineMySQL && p.Engine != api.EnginePostgreSQL:
		return errors.New("physical backups are MySQL (Percona XtraBackup) and PostgreSQL (pg_basebackup) only")
	case p.Mode == api.LevelIncremental && p.Engine == api.EnginePostgreSQL:
		return errors.New("PostgreSQL backups are full only")
	case p.Mode != api.LevelFull && p.Mode != api.LevelIncremental:
		return fmt.Errorf("mode must be %s or %s", api.LevelFull, api.LevelIncremental)
	case p.Mode == api.LevelIncremental && p.Method != api.MethodPhysical:
		return errors.New("incremental backups are physical only")
	case p.Threads < 1 || p.Threads > 64:
		return errors.New("threads must be 1..64")
	case p.Retention.Daily < 1 || p.Retention.Weekly < 0 || p.Retention.Monthly < 0:
		return errors.New("retention: daily >= 1, weekly and monthly >= 0")
	case p.BinlogDays < 1:
		return errors.New("binlog_days must be >= 1")
	case p.Storage != "" && p.Location == api.LocationLocal:
		return errors.New("storage names an S3 storage: not with location local")
	case p.IncrMax < 0 || p.IncrMax > 100:
		return errors.New("incr_max must be 0..100")
	}
	bp := api.BackupParams{Location: p.Location, LocalPath: p.LocalPath, LocalKeep: p.LocalKeep, LocalMaxGB: p.LocalMaxGB}
	if err := bp.CheckLocation(); err != nil {
		return err
	}
	if p.Mode == api.LevelIncremental {
		if _, err := cronParser.Parse(p.IncrCron); err != nil {
			return fmt.Errorf("incr_cron %q: %v", p.IncrCron, err)
		}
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
	if !api.BackupEngine(engine) {
		writeErr(w, http.StatusBadRequest, "engine must be mysql, mongodb or mssql")
		return
	}
	p, err := s.effectivePolicy(r.Context(), a.Env, a.Hostname, engine)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	// the agent gets the named storage itself; a storage deleted meanwhile leaves it nil and
	// its backups fail with the agent's own message
	p.Resolved, _ = s.resolveStorage(r.Context(), p.Storage)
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
	if p.Method == "" {
		p.Method = api.DefaultBackupMethod(p.Engine)
	}
	if p.Mode == "" {
		p.Mode = api.LevelFull
	}
	d := api.DefaultBackupPolicy(p.Env, p.Engine)
	if p.Location == "" {
		p.Location = api.LocationS3
	}
	if p.LocalPath == "" {
		p.LocalPath = d.LocalPath
	}
	if p.LocalKeep == 0 {
		p.LocalKeep = d.LocalKeep
	}
	if p.IncrCron == "" {
		p.IncrCron = d.IncrCron
	}
	if p.IncrMax == 0 {
		p.IncrMax = d.IncrMax
	}
	if p.Storage == api.DefaultStorage {
		p.Storage = ""
	}
	p.Resolved = nil
	if err := validPolicy(p); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a, err := s.store.GetAgentByHostname(r.Context(), p.Hostname)
	if err != nil || a.Env != p.Env {
		writeErr(w, http.StatusNotFound, fmt.Sprintf("no agent registered for host %s in %s", p.Hostname, p.Env))
		return
	}
	if tool := missingBackupTool(a, p.Engine); p.Enabled && tool != "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("backup tool %s is not installed on %s: install it first (server edit)", tool, p.Hostname))
		return
	}
	if tool := missingPhysicalTool(a, p.Engine); p.Enabled && p.Method == api.MethodPhysical && tool != "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("physical backups need %s on %s: install it first (server edit)", tool, p.Hostname))
		return
	}
	if _, err := s.resolveStorage(r.Context(), p.Storage); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	old, err := s.effectivePolicy(r.Context(), p.Env, p.Hostname, p.Engine)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if need := policyRole(p.Env, old, &p); !o.can(p.Env, need) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s to turn backups or PITR off", need, p.Env))
		return
	}
	p.UpdatedBy, p.UpdatedAt = o.User, s.now()
	if err := s.store.PutBackupPolicy(r.Context(), p); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "backup_policy.put", p.Hostname, p.Env, map[string]any{"policy": p, "before": old})
	writeJSON(w, http.StatusOK, p)
}

// policyRole is the role a change of settings needs: operator, admin to turn automatic backups
// or PITR off in prod (docs/backup-redesign.md 7). p nil is a reset to the default (off).
func policyRole(env api.Env, old api.BackupPolicy, p *api.BackupPolicy) api.Role {
	if env != api.EnvProd {
		return api.RoleOperator
	}
	var on, pitr bool
	if p != nil {
		on, pitr = p.Enabled, p.PITR
	}
	if (old.Enabled && !on) || (old.PITR && !pitr) {
		return api.RoleAdmin
	}
	return api.RoleOperator
}

// handleDeleteBackupPolicy: DELETE /v1/backup-policies?env=&host=&engine= resets a server's
// settings to the default (off).
func (s *Server) handleDeleteBackupPolicy(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	env, host, engine := api.Env(q.Get("env")), q.Get("host"), q.Get("engine")
	if !env.Valid() || engine == "" || host == "" {
		writeErr(w, http.StatusBadRequest, "env, host and engine are required")
		return
	}
	old, err := s.effectivePolicy(r.Context(), env, host, engine)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if need := policyRole(env, old, nil); !o.can(env, need) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s to turn backups or PITR off", need, env))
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

// missingPhysicalTool is the engine's physical backup tool when the host's inventory has no
// such package ("" when it is there or the inventory says nothing).
func missingPhysicalTool(a api.Agent, engine string) string {
	t, ok := catalog.PhysicalTool(engine)
	if !ok || a.Inventory == nil {
		return ""
	}
	for _, pk := range a.Inventory.Packages {
		if pk.Name == t.Package {
			return ""
		}
	}
	return t.Package
}

// missingTablePITRTool is pt-binlog-backfill when the host's inventory lacks it ("" when it is
// there or the inventory says nothing): MySQL table point-in-time restores need it.
func missingTablePITRTool(a api.Agent) string {
	t, ok := catalog.TablePITRTool(api.EngineMySQL)
	if !ok || a.Inventory == nil {
		return ""
	}
	for _, pk := range a.Inventory.Packages {
		if pk.Name == t.Package {
			return ""
		}
	}
	return t.Package
}

// missingBackupTool is the engine's backup tool when the host's inventory shows the engine
// without it ("" when it is there or the inventory says nothing). Installing an engine does
// not install its tools.
func missingBackupTool(a api.Agent, engine string) string {
	bt, ok := catalog.BackupTool(engine)
	if !ok || a.Inventory == nil {
		return ""
	}
	engineThere := false
	for _, pk := range a.Inventory.Packages {
		switch pk.Name {
		case bt.Package:
			return ""
		case engine:
			engineThere = true
		}
	}
	if !engineThere {
		return ""
	}
	return bt.Package
}
