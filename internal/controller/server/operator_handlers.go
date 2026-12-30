package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// OperatorHandler is the unix-socket API used by dbactl (DESIGN 3.3).
func (s *Server) OperatorHandler() http.Handler { return s.requireOperator(s.operatorMux()) }

// operatorMux routes the operator API. The web UI serves an allowlist of the same routes
// with the caller taken from its session instead of SO_PEERCRED (docs/webui.md 3.3).
func (s *Server) operatorMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/whoami", s.handleWhoAmI)
	mux.HandleFunc("POST /v1/tokens", s.handleCreateToken)
	mux.HandleFunc("GET /v1/agents", s.handleListAgents)
	mux.HandleFunc("POST /v1/jobs", s.handleCreateJob)
	mux.HandleFunc("GET /v1/jobs", s.handleListJobs)
	mux.HandleFunc("GET /v1/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("POST /v1/jobs/{id}/cancel", s.handleCancelJob)
	mux.HandleFunc("POST /v1/changes", s.handleCreateChange)
	mux.HandleFunc("GET /v1/changes", s.handleListChanges)
	mux.HandleFunc("GET /v1/changes/{id}", s.handleGetChange)
	mux.HandleFunc("POST /v1/changes/{id}/cancel", s.handleCancelChange)
	mux.HandleFunc("GET /v1/datadog", s.handleDatadogStatus)
	mux.HandleFunc("PUT /v1/datadog/key", s.handleSetDatadogKey)
	mux.HandleFunc("POST /v1/rollouts", s.handleCreateRollout)
	mux.HandleFunc("GET /v1/rollouts", s.handleListRollouts)
	mux.HandleFunc("GET /v1/rollouts/{id}", s.handleGetRollout)
	mux.HandleFunc("POST /v1/rollouts/{id}/cancel", s.handleCancelRollout)
	mux.HandleFunc("PUT /v1/agents/{host}/maintenance", s.handleSetMaintenance)
	mux.HandleFunc("GET /v1/agents/{host}/maintenance", s.handleAgentMaintenance)
	mux.HandleFunc("GET /v1/agents/{host}/versions", s.handleAgentVersions)
	mux.HandleFunc("PUT /v1/agents/{host}/auto-upgrade", s.handleSetAutoUpgrade)
	mux.HandleFunc("GET /v1/auto-upgrade", s.handleListEnvAutoUpgrade)
	mux.HandleFunc("PUT /v1/envs/{env}/auto-upgrade", s.handleSetEnvAutoUpgrade)
	mux.HandleFunc("GET /v1/recommendations", s.handleListRecommendations)
	mux.HandleFunc("PUT /v1/recommendations", s.handlePutRecommendation)
	mux.HandleFunc("DELETE /v1/recommendations/{program}/{repo}", s.handleDeleteRecommendation)
	mux.HandleFunc("PUT /v1/roles", s.handleSetRole)
	mux.HandleFunc("GET /v1/secrets", s.handleListSecrets)
	mux.HandleFunc("GET /v1/credentials", s.handleListCredentials)
	mux.HandleFunc("GET /v1/secrets/{host}/{name}", s.handleReadSecret)
	mux.HandleFunc("POST /v1/vault/rekey", s.handleRekey)
	mux.HandleFunc("POST /v1/vault/export", s.handleExportKeys)
	mux.HandleFunc("GET /v1/vault", s.handleVaultStatus)
	mux.HandleFunc("GET /v1/mask-sets", s.handleListMaskSets)
	mux.HandleFunc("GET /v1/mask-sets/{name}", s.handleGetMaskSet)
	mux.HandleFunc("PUT /v1/mask-sets/{name}", s.handlePutMaskSet)
	mux.HandleFunc("DELETE /v1/mask-sets/{name}", s.handleDeleteMaskSet)
	mux.HandleFunc("POST /v1/vault/seal", s.handleVaultSeal)
	mux.HandleFunc("POST /v1/vault/unseal", s.handleVaultUnseal)
	mux.HandleFunc("POST /v1/schedules", s.handleCreateSchedule)
	mux.HandleFunc("GET /v1/schedules", s.handleListSchedules)
	mux.HandleFunc("GET /v1/schedules/{key}", s.handleGetSchedule)
	mux.HandleFunc("POST /v1/schedules/{key}/enable", s.handleSetScheduleEnabled(true))
	mux.HandleFunc("POST /v1/schedules/{key}/disable", s.handleSetScheduleEnabled(false))
	mux.HandleFunc("GET /v1/compat", s.handleListCompat)
	mux.HandleFunc("GET /v1/system", s.handleSystem)
	mux.HandleFunc("PUT /v1/compat", s.handlePutCompat)
	mux.HandleFunc("DELETE /v1/compat/{pkg}/{series}", s.handleDeleteCompat)
	mux.HandleFunc("GET /v1/backups", s.handleListBackups)
	mux.HandleFunc("GET /v1/backups/{id}", s.handleGetBackup)
	mux.HandleFunc("DELETE /v1/backups/{id}", s.handleDeleteBackup)
	mux.HandleFunc("POST /v1/backups/{id}/copy", s.handleCopyBackup)
	mux.HandleFunc("GET /v1/storages", s.handleListStorages)
	mux.HandleFunc("GET /v1/storages/usage", s.handleStorageUsage)
	mux.HandleFunc("PUT /v1/storages", s.handlePutStorage)
	mux.HandleFunc("DELETE /v1/storages/{name}", s.handleDeleteStorage)
	mux.HandleFunc("POST /v1/restores/plan", s.handleRestorePlan)
	mux.HandleFunc("POST /v1/replicas", s.handleCreateReplica)
	mux.HandleFunc("POST /v1/switchovers", s.handleSwitchover)
	mux.HandleFunc("POST /v1/failover-backfills", s.handleFailoverBackfill)
	mux.HandleFunc("POST /v1/mssql/patches", s.handleMSSQLPatch)
	mux.HandleFunc("POST /v1/mssql/installs", s.handleMSSQLInstall)
	mux.HandleFunc("POST /v1/replicas/remove", s.handleRemoveMember)
	mux.HandleFunc("POST /v1/rolling-upgrades", s.handleRollingUpgrade)
	mux.HandleFunc("GET /v1/pitr", s.handlePITR)
	mux.HandleFunc("GET /v1/backup-policies", s.handleListBackupPolicies)
	mux.HandleFunc("GET /v1/backup-policies/effective", s.handleEffectiveBackupPolicy)
	mux.HandleFunc("PUT /v1/backup-policies", s.handlePutBackupPolicy)
	mux.HandleFunc("DELETE /v1/backup-policies", s.handleDeleteBackupPolicy)
	mux.HandleFunc("POST /v1/retention/run", s.handleRunRetention)
	mux.HandleFunc("GET /v1/config/history", s.handleConfigHistory)
	mux.HandleFunc("GET /v1/config/show", s.handleConfigShow)
	mux.HandleFunc("GET /v1/config/diff", s.handleConfigDiff)
	mux.HandleFunc("GET /v1/conf-policies", s.handleListConfPolicies)
	mux.HandleFunc("PUT /v1/conf-policies", s.handlePutConfPolicy)
	mux.HandleFunc("POST /v1/conf-policies/apply", s.handleApplyConfPolicy)
	mux.HandleFunc("GET /v1/conf/files", s.handleListConfFiles)
	mux.HandleFunc("GET /v1/conf/backups", s.handleListConfBackups)
	mux.HandleFunc("POST /v1/conf/backups", s.handleCreateConfBackup)
	mux.HandleFunc("GET /v1/conf/backups/{id}", s.handleGetConfBackup)
	mux.HandleFunc("DELETE /v1/conf/backups/{id}", s.handleDeleteConfBackup)
	mux.HandleFunc("POST /v1/conf/restores", s.handleConfRestore)
	mux.HandleFunc("GET /v1/diag/captures", s.handleListDiagCaptures)
	mux.HandleFunc("POST /v1/diag/captures", s.handleCreateDiagCapture)
	mux.HandleFunc("GET /v1/diag/captures/{id}", s.handleGetDiagCapture)
	mux.HandleFunc("DELETE /v1/diag/captures/{id}", s.handleDeleteDiagCapture)
	mux.HandleFunc("GET /v1/diag/captures/{id}/files/{name}", s.handleDiagFile)
	mux.HandleFunc("GET /v1/diag/captures/{id}/search", s.handleDiagSearch)
	mux.HandleFunc("GET /v1/diag/captures/{id}/download", s.handleDiagDownload)
	mux.HandleFunc("GET /v1/diag/policies", s.handleListDiagPolicies)
	mux.HandleFunc("GET /v1/diag/policies/{host}", s.handleGetDiagPolicy)
	mux.HandleFunc("PUT /v1/diag/policies/{host}", s.handlePutDiagPolicy)
	mux.HandleFunc("GET /v1/log-policies", s.handleListLogPolicies)
	mux.HandleFunc("GET /v1/log-policies/{host}", s.handleGetLogPolicy)
	mux.HandleFunc("PUT /v1/log-policies/{host}", s.handlePutLogPolicy)
	mux.HandleFunc("GET /v1/log-status", s.handleListLogStatus)
	mux.HandleFunc("GET /v1/log/secrets", s.handleLogSecrets)
	mux.HandleFunc("PUT /v1/log/secrets/{name}", s.handleSetLogSecret)
	mux.HandleFunc("GET /v1/log-sources", s.handleListLogSources)
	mux.HandleFunc("GET /v1/log-sources/{name}", s.handleGetLogSource)
	mux.HandleFunc("PUT /v1/log-sources/{name}", s.handlePutLogSource)
	mux.HandleFunc("DELETE /v1/log-sources/{name}", s.handleDeleteLogSource)
	mux.HandleFunc("POST /v1/log-sources/{name}/check", s.handleCheckLogSource)
	mux.HandleFunc("POST /v1/log-sources/browse", s.handleBrowseLogSources)
	mux.HandleFunc("GET /v1/logs/search", s.handleLogSearch)
	mux.HandleFunc("GET /v1/logs/volume", s.handleLogVolume)
	mux.HandleFunc("GET /v1/logs/storage", s.handleLogStorage)
	mux.HandleFunc("GET /v1/logs/slow", s.handleLogSlow)
	mux.HandleFunc("GET /v1/logs/queries", s.handleLogQueries)
	mux.HandleFunc("GET /v1/logs/changes", s.handleLogChanges)
	mux.HandleFunc("GET /v1/log-auth-exceptions", s.handleListLogAuthExceptions)
	mux.HandleFunc("POST /v1/log-auth-exceptions", s.handleAddLogAuthException)
	mux.HandleFunc("DELETE /v1/log-auth-exceptions/{id}", s.handleDeleteLogAuthException)
	mux.HandleFunc("GET /v1/log-host-map", s.handleListLogHostMap)
	mux.HandleFunc("PUT /v1/log-host-map/{hostname}", s.handlePutLogHostMap)
	mux.HandleFunc("DELETE /v1/log-host-map/{hostname}", s.handleDeleteLogHostMap)
	mux.HandleFunc("GET /v1/log-collector", s.handleListLogCollectors)
	mux.HandleFunc("PUT /v1/log-collector", s.handlePutLogCollector)
	mux.HandleFunc("DELETE /v1/log-collector/{hostname}", s.handleDeleteLogCollector)
	mux.HandleFunc("GET /v1/audit", s.handleListAudit)
	mux.HandleFunc("GET /v1/alerts", s.handleListAlerts)
	mux.HandleFunc("GET /v1/alerts/kinds", s.handleAlertKinds)
	mux.HandleFunc("GET /v1/alerts/rules", s.handleListAlertRules)
	mux.HandleFunc("PUT /v1/alerts/rules", s.handlePutAlertRule)
	mux.HandleFunc("DELETE /v1/alerts/rules", s.handleDeleteAlertRule)
	mux.HandleFunc("GET /v1/alerts/{id}/summaries", s.handleAlertSummaries)
	mux.HandleFunc("GET /v1/web/users", s.handleListWebUsers)
	mux.HandleFunc("POST /v1/web/users", s.handleCreateWebUser)
	mux.HandleFunc("POST /v1/web/users/{user}/reset", s.handleResetWebUser)
	mux.HandleFunc("POST /v1/web/users/{user}/disable", s.handleSetWebUserDisabled(true))
	mux.HandleFunc("POST /v1/web/users/{user}/enable", s.handleSetWebUserDisabled(false))
	return mux
}

type operator struct {
	User  string
	Roles []api.UserRole
}

func (o operator) can(env api.Env, want api.Role) bool {
	return policy.Allows(policy.RoleIn(o.Roles, env), want)
}

type opCtxKey struct{}

// requireOperator identifies the OS user on the other end of the unix socket.
func (s *Server) requireOperator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, err := s.peerUser(r)
		if err != nil {
			s.log.Warn("operator identification failed", "err", err)
			writeErr(w, http.StatusUnauthorized, "cannot identify caller: "+err.Error())
			return
		}
		roles, err := s.store.ListUserRoles(r.Context(), user)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		if len(roles) == 0 {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("user %q has no role; ask an admin to run: dbactl role set %s <env> <role>", user, user))
			return
		}
		next.ServeHTTP(w, withOperator(r, operator{User: user, Roles: roles}))
	})
}

func opFrom(r *http.Request) operator { return r.Context().Value(opCtxKey{}).(operator) }

func withOperator(r *http.Request, o operator) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), opCtxKey{}, o))
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	writeJSON(w, http.StatusOK, api.WhoAmI{User: o.User, Roles: o.Roles})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.CreateTokenRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Hostname == "" || !req.Env.Valid() {
		writeErr(w, http.StatusBadRequest, "hostname and a valid env (prod|stg|dev) are required")
		return
	}
	if !o.can(req.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(req.Env))
		return
	}
	if req.TTL <= 0 || req.TTL > 7*24*time.Hour {
		req.TTL = 24 * time.Hour
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeErr(w, http.StatusInternalServerError, "rng failure")
		return
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	if err := s.store.CreateEnrollToken(r.Context(), store.EnrollToken{
		Hash: TokenHash(token), Hostname: req.Hostname, Env: req.Env,
		CreatedBy: o.User, CreatedAt: now, ExpiresAt: now.Add(req.TTL),
	}); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "token.create", req.Hostname, req.Env, map[string]string{"ttl": req.TTL.String()})
	writeJSON(w, http.StatusCreated, api.CreateTokenResponse{
		Token: token, ExpiresAt: now.Add(req.TTL), CAFingerprint: s.ca.Fingerprint(), ControllerURL: s.cfg.ControllerURL,
	})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	all, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Agent{}
	for _, a := range all {
		if o.can(a.Env, api.RoleViewer) {
			out = append(out, a)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.CreateJobRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
			return
		}
		s.storeErr(w, err)
		return
	}
	need, err := policy.ForJob(req.Type, a.Env, req.Params)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, policy.ErrForbidden) {
			status = http.StatusForbidden
		}
		s.audit(ctx, o.User, "job.rejected", a.Hostname, a.Env, map[string]any{"type": req.Type, "reason": err.Error()})
		writeErr(w, status, err.Error())
		return
	}
	if !o.can(a.Env, need.MinRole) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s for %s", need.MinRole, a.Env, req.Type))
		return
	}
	if need.NeedConfirm && req.Confirm != a.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("%s on %s (%s) requires --confirm %s", req.Type, a.Hostname, a.Env, a.Hostname))
		return
	}
	switch req.Type {
	case policy.JobConfBackup:
		writeErr(w, http.StatusBadRequest, "a file backup is taken with POST /v1/conf/backups (dbactl conf backup run)")
		return
	case policy.JobConfRestore:
		writeErr(w, http.StatusBadRequest, "a file is restored with POST /v1/conf/restores (dbactl conf restore)")
		return
	case policy.JobConfDelete:
		writeErr(w, http.StatusBadRequest, "file copies are deleted by retention and DELETE /v1/conf/backups/{id}")
		return
	case policy.JobReplAccount, policy.JobReplicaStart, policy.JobRSJoin, policy.JobRSMemberAdd:
		writeErr(w, http.StatusBadRequest, "a replica is set up with POST /v1/replicas (dbactl replica setup)")
		return
	case policy.JobRSMemberRemove:
		writeErr(w, http.StatusBadRequest, "a member is removed with POST /v1/replicas/remove (dbactl replica remove)")
		return
	case policy.JobMSSQLPatch:
		writeErr(w, http.StatusBadRequest, "a SQL Server patch is applied with POST /v1/mssql/patches (dbactl mssql patch)")
		return
	case policy.JobMSSQLInstall:
		writeErr(w, http.StatusBadRequest, "SQL Server is installed with POST /v1/mssql/installs (dbactl mssql install)")
		return
	case policy.JobSwitchoverDemote, policy.JobSwitchoverPromote, policy.JobSwitchoverRevert, policy.JobRSStepDown:
		writeErr(w, http.StatusBadRequest, "a switchover is made with POST /v1/switchovers (dbactl replica switchover)")
		return
	case policy.JobFailoverBackfill:
		writeErr(w, http.StatusBadRequest, "it is made with POST /v1/failover-backfills (dbactl replica backfill)")
		return
	case policy.JobCredentialRotate, policy.JobCredentialReset:
		if why := pgCredentialRefusal(req.Type, a, req.Params); why != "" {
			writeErr(w, http.StatusBadRequest, why)
			return
		}
	case policy.JobMajorUpgrade:
		// docs/major-upgrade.md 3: one server at a time, in its window, with the file backup
		writeErr(w, http.StatusBadRequest, "a major upgrade is a change step: dbactl change apply --host <host> --item <program>:major@<repo> (check it first with dbactl upgrade check)")
		return
	case policy.JobAgentUpdate:
		var p struct {
			Repo string `json:"repo"`
		}
		if json.Unmarshal(req.Params, &p) == nil && p.Repo != "" {
			// docs/major-upgrade.md 11: like the other majors, one server at a time as a change
			writeErr(w, http.StatusBadRequest, "a dba-agent major update is a change step: dbactl change apply --host <host> --item dba-agent:major@<repo>")
			return
		}
	}
	if req.NotBefore != nil && req.NotAfter != nil && !req.NotAfter.After(*req.NotBefore) {
		writeErr(w, http.StatusBadRequest, "not_after must be after not_before")
		return
	}
	params, err := s.prepareParams(ctx, req.Type, a.Env, req.Params)
	if err == nil {
		params, err = s.prepareStorageParams(ctx, req.Type, a, params)
	}
	if err == nil {
		err = s.checkRestorePlan(ctx, o, a, req.Type, params)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Type == policy.JobBackup {
		var bp api.BackupParams
		if json.Unmarshal(params, &bp) != nil || bp.Note == "" {
			writeErr(w, http.StatusBadRequest, errNoNote.Error())
			return
		}
	}
	now := s.now()
	j := api.Job{
		ID: newID("j-", now), Type: req.Type, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now,
		NotBefore: req.NotBefore, NotAfter: req.NotAfter,
	}
	if err := s.store.CreateJob(ctx, j); err != nil {
		s.storeErr(w, err)
		return
	}
	s.notify.notify(a.ID)
	s.audit(ctx, o.User, "job.create", j.ID, a.Env, map[string]any{"type": j.Type, "host": a.Hostname, "params": j.Params})
	if strings.HasPrefix(need.Reason, "prod data") {
		s.alertAbout(a.Env, j.ID, notify.Warning, kJobProdData, "prod 데이터를 다루는 실행이 만들어졌습니다.\n사용자: %s\n서버: %s\n실행: %s (%s)\n이유: %s", o.User, a.Hostname, j.ID, j.Type, need.Reason)
	}
	writeJSON(w, http.StatusCreated, j)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.JobFilter{State: api.JobState(q.Get("state")), RunID: q.Get("run")}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		f.Limit = n
	}
	if h := q.Get("host"); h != "" {
		a, err := s.store.GetAgentByHostname(r.Context(), h)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		f.AgentID = a.ID
	}
	jobs, err := s.store.ListJobs(r.Context(), f)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Job{}
	for _, j := range jobs {
		if o.can(j.Env, api.RoleViewer) {
			out = append(out, j)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	j, err := s.store.GetJob(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !o.can(j.Env, api.RoleViewer) && !ownLogJob(o, j) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	ev, err := s.store.ListJobEvents(r.Context(), j.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	// ?after=n skips the first n events: a page polling a long job fetches only new lines
	if n, err := strconv.Atoi(r.URL.Query().Get("after")); err == nil && n > 0 {
		ev = ev[min(n, len(ev)):]
	}
	writeJSON(w, http.StatusOK, api.JobDetail{Job: j, Events: ev})
}

// ownLogJob: a log_source_check or log_source_browse runs on the collector, whose env (prod) may
// not be the env of the source; the admin who sent it reads its result (docs/log-collection.md 9 ②).
func ownLogJob(o operator, j api.Job) bool {
	return j.CreatedBy == o.User && (j.Type == api.JobLogSourceCheck || j.Type == api.JobLogSourceBrowse)
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	j, err := s.store.GetJob(ctx, r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !o.can(j.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(j.Env))
		return
	}
	if !api.CanTransition(j.State, api.JobCanceled) {
		writeErr(w, http.StatusConflict, fmt.Sprintf("job is %s; only PENDING or ACCEPTED jobs can be canceled", j.State))
		return
	}
	j, err = s.store.UpdateJob(ctx, j.ID, store.JobUpdate{From: j.State, To: api.JobCanceled, Message: "canceled by " + o.User, Time: s.now()})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "job.cancel", j.ID, j.Env, nil)
	s.switchoverEnded(ctx, j)
	if j.ChangeID != "" {
		s.settleChange(ctx, j.ChangeID)
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) handleSetRole(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.UserRole
	if !readJSON(w, r, &req) {
		return
	}
	if req.User == "" || !req.Env.Valid() || req.Role.Rank() == 0 {
		writeErr(w, http.StatusBadRequest, "user, env (prod|stg|dev) and role (viewer|operator|admin) are required")
		return
	}
	if !o.can(req.Env, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "admin role required in "+string(req.Env))
		return
	}
	if err := s.store.SetUserRole(r.Context(), req); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "role.set", req.User, req.Env, req)
	writeJSON(w, http.StatusOK, req)
}
