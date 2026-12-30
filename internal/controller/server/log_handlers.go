package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Log analysis (docs/log-collection.md 5): local log policies, the plan agents read every minute,
// the states they report, and the ClickHouse account passwords kept in the vault.

// logOn says whether log analysis is configured.
func (s *Server) logOn() bool { return s.cfg.Log.ClickHouseURL != "" }

// logDatabase is the ClickHouse database of env (LA19).
func (s *Server) logDatabase(env api.Env) string { return s.cfg.Log.DatabasePrefix + "_" + string(env) }

// ClickHouse account passwords in the vault (5.1). Which role may set each is in logSecretEnvs.
const (
	logSecretRelay     = "clickhouse.relay"
	logSecretEvents    = "clickhouse.events"
	logSecretReader    = "clickhouse.reader"
	logSecretCollector = "clickhouse.ingest.collector"
	logSecretIngest    = "clickhouse.ingest." // + env
	logSecretSlackBot  = "slack.bot_token"    // Slack bot token, chat.postMessage (10, LA37)
	logSecretSlackApp  = "slack.app_token"    // Slack app-level token, Socket Mode (DESIGN 9.7)
	logSecretModel     = "anthropic.api_key"  // the alert summary's model API key (10)
)

// logSecretNames are every name, in display order.
func logSecretNames() []string {
	n := []string{logSecretRelay, logSecretEvents, logSecretReader, logSecretCollector, logSecretSlackBot, logSecretSlackApp, logSecretModel}
	for _, e := range allEnvs {
		n = append(n, logSecretIngest+string(e))
	}
	return n
}

// logSecretEnv is the env whose admin may set name; "" means an admin of every env.
func (s *Server) logSecretEnv(ctx context.Context, name string) (api.Env, bool) {
	if e, ok := strings.CutPrefix(name, logSecretIngest); ok && api.Env(e).Valid() {
		return api.Env(e), true
	}
	if n, ok := strings.CutPrefix(name, logSecretMSSQL); ok {
		src, err := s.store.GetLogSource(ctx, n)
		if err != nil || src.Kind != api.LogKindRDS {
			return "", false
		}
		return "", true // an rds source reads every env (logCrossEnv)
	}
	return "", slices.Contains(logSecretNames(), name)
}

// logSecret opens a ClickHouse password; ErrNotFound when none is set.
func (s *Server) logSecret(ctx context.Context, name string) (string, error) {
	r, err := s.store.GetGlobalSecret(ctx, name, 0)
	if err != nil {
		return "", err
	}
	plain, err := s.vault.Open(r.KeyID, secretAAD("", r.Name, r.Version), r.WrappedDEK, r.Ciphertext)
	return string(plain), err
}

// handleLogSecrets: GET /v1/log/secrets — whether each password is set, never the value.
func (s *Server) handleLogSecrets(w http.ResponseWriter, r *http.Request) {
	out := []api.LogSecretStatus{}
	names := logSecretNames()
	srcs, err := s.store.ListLogSources(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for _, src := range srcs {
		if src.Location.MSSQLAuditUser != "" {
			names = append(names, logSecretMSSQL+src.Name)
		}
	}
	for _, n := range names {
		st := api.LogSecretStatus{Name: n}
		rec, err := s.store.GetGlobalSecret(r.Context(), n, 0)
		switch {
		case err == nil:
			at := rec.CreatedAt
			st.Set, st.Version, st.SetBy, st.SetAt = true, rec.Version, rec.CreatedBy, &at
		case !errors.Is(err, store.ErrNotFound):
			s.storeErr(w, err)
			return
		}
		out = append(out, st)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSetLogSecret: PUT /v1/log/secrets/{name} — admin of the env (ingest.<env>) or of every env.
func (s *Server) handleSetLogSecret(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	name := r.PathValue("name")
	env, ok := s.logSecretEnv(r.Context(), name)
	if !ok {
		writeErr(w, http.StatusNotFound, fmt.Sprintf("unknown name %q: one of %s, %s<rds source>", name,
			strings.Join(logSecretNames(), ", "), logSecretMSSQL))
		return
	}
	if (env == "" && !o.adminEverywhere()) || (env != "" && !o.can(env, api.RoleAdmin)) {
		writeErr(w, http.StatusForbidden, "admin role required")
		return
	}
	var req api.PutSecretRequest
	if !readJSON(w, r, &req) {
		return
	}
	v := strings.TrimRight(req.Value, "\r\n")
	if len(v) < 8 || len(v) > 256 || !utf8.ValidString(v) || strings.ContainsAny(v, "\r\n") {
		writeErr(w, http.StatusBadRequest, "the value must be 8-256 characters on one line")
		return
	}
	ctx := r.Context()
	ver, err := s.store.PutGlobalSecret(ctx, name, o.User, s.now(), func(ver int) (string, []byte, []byte, error) {
		return s.vault.Seal(secretAAD("", name, ver), []byte(v))
	})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	envs := allEnvs
	if env != "" {
		envs = []api.Env{env}
	}
	for _, e := range envs {
		s.audit(ctx, o.User, "log.secret_set", name, e, map[string]int{"version": ver})
	}
	s.relay.forget()
	s.handleLogSecrets(w, r)
}

// effectiveLogPolicy is the stored policy, else the default (off).
func (s *Server) effectiveLogPolicy(ctx context.Context, env api.Env, host string) (api.LogPolicy, error) {
	p, err := s.store.GetLogPolicy(ctx, env, host)
	if errors.Is(err, store.ErrNotFound) {
		return api.DefaultLogPolicy(env, host), nil
	}
	return p, err
}

// handleAgentLogPlan: GET /v1/agents/{id}/log-plan (4.1).
func (s *Server) handleAgentLogPlan(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	ctx := r.Context()
	p, err := s.effectiveLogPolicy(ctx, a.Env, a.Hostname)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	plan := api.LogPlan{Env: a.Env, Hostname: a.Hostname}
	if !s.logOn() {
		writeJSON(w, http.StatusOK, plan)
		return
	}
	rp, err := s.remotePlan(ctx, a)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if rp != nil {
		// a collector (7.3): its own local sources go the same way as the remote ones
		plan.Remote = rp
		if p.Enabled {
			plan.Enabled, plan.Sources, plan.BackfillHours, plan.MaxLinesPerSec = true, p.Sources, p.BackfillHours, p.MaxLinesPerSec
		}
		if plan.Sink, err = s.collectorSink(ctx); err != nil {
			s.secretErr(w, err)
			return
		}
		if plan.Sink.Kind == api.LogSinkDirect {
			plan.Sink.Database = s.logDatabase(a.Env)
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if !p.Enabled {
		writeJSON(w, http.StatusOK, plan)
		return
	}
	plan.Enabled, plan.Sources, plan.BackfillHours, plan.MaxLinesPerSec = true, p.Sources, p.BackfillHours, p.MaxLinesPerSec
	plan.Sink = api.LogSink{Kind: api.LogSinkRelay}
	if s.cfg.Log.SinkOf(string(a.Env)) == api.LogSinkDirect {
		plan.Sink = api.LogSink{Kind: api.LogSinkDirect, URL: s.cfg.Log.ClickHouseURL, Database: s.logDatabase(a.Env),
			User: "ingest_" + string(a.Env)}
		ca, err := s.relay.caPEM(s.cfg.Log.CAFile)
		if err != nil {
			s.log.Error("log: clickhouse ca", "err", err)
			plan.Sink.Note = "the controller cannot read log.ca_file"
		}
		plan.Sink.CAPEM = ca
		pw, err := s.logSecret(ctx, logSecretIngest+string(a.Env))
		switch {
		case errors.Is(err, store.ErrNotFound):
			plan.Sink.Note = "no password: dbactl log secret set " + logSecretIngest + string(a.Env)
		case err != nil:
			s.secretErr(w, err)
			return
		default:
			plan.Sink.Password = pw
		}
	}
	writeJSON(w, http.StatusOK, plan)
}

// logMaxStatus bounds one status report: a collector reports a stream per instance and type.
const logMaxStatus = 5000

// validLogSource says whether an agent may report src: a local source (L1).
func validLogSource(src string) bool { return slices.Contains(api.LogLocalSources, src) }

var logStates = []string{api.LogStateOK, api.LogStateWaiting, api.LogStateFailing, api.LogStateStopped,
	api.LogStateAbsent, api.LogStateUnmapped, api.LogStateSkipped}

// handleAgentLogStatus: POST /v1/agents/{id}/log-status (4.7).
func (s *Server) handleAgentLogStatus(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var rep api.LogStatusReport
	if !readJSON(w, r, &rep) {
		return
	}
	if len(rep.Sources) > logMaxStatus {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("at most %d sources", logMaxStatus))
		return
	}
	ctx := r.Context()
	var srcs map[string]api.LogSource
	now := s.now()
	seen := map[string]bool{}
	sts := make([]api.LogStatus, 0, len(rep.Sources))
	var cursors []api.LogCursor
	for _, src := range rep.Sources {
		if seen[src.Source] {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("source %q twice", src.Source))
			return
		}
		seen[src.Source] = true
		remote := false
		if src.Source == api.LogSrcMySQLAuditVars {
			if len(src.Cursor) > 4096 {
				writeErr(w, http.StatusBadRequest, "audit variables: at most 4096 bytes")
				return
			}
		} else if !validLogSource(src.Source) {
			if _, _, ok := api.LogRemoteSourceOf(src.Source); !ok || len(src.Source) > 512 {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("source %q: unknown", src.Source))
				return
			}
			if srcs == nil {
				var err error
				if srcs, err = s.logSources(ctx); err != nil {
					s.storeErr(w, err)
					return
				}
			}
			if !remoteStatusOK(srcs, a, src.Source) {
				continue // handed over or deleted since the agent's last plan
			}
			remote = true
		} else if len(src.Cursor) > 0 {
			src.Cursor = nil
		}
		if !slices.Contains(logStates, src.State) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("state %q: one of %v", src.State, logStates))
			return
		}
		src.Error = clipText(src.Error, 1000)
		src.File = clipText(src.File, 1024)
		if len(src.Cursor) > 4096 {
			writeErr(w, http.StatusBadRequest, "cursor over 4096 bytes")
			return
		}
		if src.LastSentAt != nil {
			t := src.LastSentAt.UTC()
			src.LastSentAt = &t
		}
		if remote && len(src.Cursor) > 0 {
			if !json.Valid(src.Cursor) {
				writeErr(w, http.StatusBadRequest, "cursor of "+src.Source+" is not JSON")
				return
			}
			cursors = append(cursors, api.LogCursor{Source: src.Source, AgentID: a.ID, Cursor: src.Cursor, UpdatedAt: now})
		}
		sts = append(sts, api.LogStatus{AgentID: a.ID, Env: a.Env, Hostname: a.Hostname, LogSourceStatus: src, UpdatedAt: now})
	}
	// positions first: a status without its position would make a new collector start over
	if err := s.store.PutLogCursors(ctx, cursors); err != nil {
		s.storeErr(w, err)
		return
	}
	if err := s.store.PutLogStatus(ctx, sts, a.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// clipText cuts s to at most n bytes on a rune boundary.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// handleListLogPolicies: GET /v1/log-policies?host= — every registered server with its policy.
func (s *Server) handleListLogPolicies(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	stored, err := s.store.ListLogPolicies(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byKey := map[[2]string]api.LogPolicy{}
	for _, p := range stored {
		byKey[[2]string{string(p.Env), p.Hostname}] = p
	}
	host := r.URL.Query().Get("host")
	out := []api.LogPolicy{}
	for _, a := range agents {
		if !o.can(a.Env, api.RoleViewer) || (host != "" && a.Hostname != host) {
			continue
		}
		p, ok := byKey[[2]string{string(a.Env), a.Hostname}]
		if !ok {
			p = api.DefaultLogPolicy(a.Env, a.Hostname)
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return envRank(out[i].Env) < envRank(out[j].Env)
		}
		return out[i].Hostname < out[j].Hostname
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) logPolicyAgent(w http.ResponseWriter, r *http.Request) (api.Agent, bool) {
	a, err := s.store.GetAgentByHostname(r.Context(), r.PathValue("host"))
	if err != nil || !opFrom(r).can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+r.PathValue("host"))
		return a, false
	}
	return a, true
}

// handleGetLogPolicy: GET /v1/log-policies/{host}
func (s *Server) handleGetLogPolicy(w http.ResponseWriter, r *http.Request) {
	a, ok := s.logPolicyAgent(w, r)
	if !ok {
		return
	}
	p, err := s.effectiveLogPolicy(r.Context(), a.Env, a.Hostname)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handlePutLogPolicy: PUT /v1/log-policies/{host} (operator of the env; audited)
func (s *Server) handlePutLogPolicy(w http.ResponseWriter, r *http.Request) {
	a, ok := s.logPolicyAgent(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	var p api.LogPolicy
	if !readJSON(w, r, &p) {
		return
	}
	if !o.can(a.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s to change a log policy", a.Env))
		return
	}
	if (p.Env != "" && p.Env != a.Env) || (p.Hostname != "" && p.Hostname != a.Hostname) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("the policy is of %s %s", a.Env, a.Hostname))
		return
	}
	p.Env, p.Hostname, p.Builtin = a.Env, a.Hostname, false
	if err := p.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	old, err := s.effectiveLogPolicy(ctx, a.Env, a.Hostname)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	p.UpdatedBy, p.UpdatedAt = o.User, s.now()
	if err := s.store.PutLogPolicy(ctx, p); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "log.policy", a.Hostname, a.Env, map[string]any{"policy": p, "before": old})
	writeJSON(w, http.StatusOK, p)
}

// handleListLogStatus: GET /v1/log-status?host= — source states of servers the caller can see.
func (s *Server) handleListLogStatus(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	list, err := s.store.ListLogStatus(r.Context(), r.URL.Query().Get("host"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.LogStatus{}
	for _, st := range list {
		if o.can(st.Env, api.RoleViewer) {
			out = append(out, st)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return envRank(out[i].Env) < envRank(out[j].Env)
		}
		return false
	})
	writeJSON(w, http.StatusOK, out)
}
