package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Remote log sources (docs/log-collection.md 3.4-3.6, 5.4, 7.3): registered by admins, read by a
// collector agent, whose positions the controller keeps so another collector can go on.

// logSecretMSSQL + source name is the password of an rds source's MSSQL audit login (LA31).
const logSecretMSSQL = "mssql."

var mssqlLogin = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// logCrossEnv says whether rows of a source kind may be of any env: the env is found per server
// (rds tag, ec2 and upload host mapping). Such sources need an admin of every env.
func logCrossEnv(kind string) bool {
	return kind == api.LogKindRDS || kind == api.LogKindEC2 || kind == api.LogKindUpload
}

// logSourceCache keeps the sources for the relay and the status checks for a minute (5.5).
type logSourceCache struct {
	mu   sync.Mutex
	at   time.Time
	srcs map[string]api.LogSource
}

func (s *Server) logSources(ctx context.Context) (map[string]api.LogSource, error) {
	c := &s.logSrcCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.srcs != nil && s.now().Sub(c.at) < time.Minute {
		return c.srcs, nil
	}
	list, err := s.store.ListLogSources(ctx)
	if err != nil {
		return nil, err
	}
	c.srcs, c.at = map[string]api.LogSource{}, s.now()
	for _, src := range list {
		c.srcs[src.Name] = src
	}
	return c.srcs, nil
}

func (s *Server) forgetLogSources() {
	s.logSrcCache.mu.Lock()
	s.logSrcCache.srcs = nil
	s.logSrcCache.mu.Unlock()
}

// canWriteSource: admin of the source's env, or of every env for cross-env kinds.
func (o operator) canWriteSource(src api.LogSource) bool {
	if logCrossEnv(src.Kind) {
		return o.adminEverywhere()
	}
	return o.can(src.Env, api.RoleAdmin)
}

// withCollectorNames fills the hostname of each source's collector.
func (s *Server) withCollectorNames(ctx context.Context, srcs []api.LogSource) error {
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return err
	}
	byID := map[string]string{}
	for _, a := range agents {
		byID[a.ID] = a.Hostname
	}
	for i := range srcs {
		srcs[i].Collector = byID[srcs[i].CollectorID]
	}
	return nil
}

// handleListLogSources: GET /v1/log-sources — sources of envs the caller can see.
func (s *Server) handleListLogSources(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	list, err := s.store.ListLogSources(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.LogSource{}
	for _, src := range list {
		if o.can(src.Env, api.RoleViewer) {
			out = append(out, src)
		}
	}
	if err := s.withCollectorNames(r.Context(), out); err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) logSourceFor(w http.ResponseWriter, r *http.Request) (api.LogSource, bool) {
	src, err := s.store.GetLogSource(r.Context(), r.PathValue("name"))
	if err != nil || !opFrom(r).can(src.Env, api.RoleViewer) {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.storeErr(w, err)
			return src, false
		}
		writeErr(w, http.StatusNotFound, "no log source "+r.PathValue("name"))
		return src, false
	}
	return src, true
}

// handleGetLogSource: GET /v1/log-sources/{name}
func (s *Server) handleGetLogSource(w http.ResponseWriter, r *http.Request) {
	src, ok := s.logSourceFor(w, r)
	if !ok {
		return
	}
	l := []api.LogSource{src}
	if err := s.withCollectorNames(r.Context(), l); err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, l[0])
}

// resolveCollector turns the collector a request names (hostname or ID) into an agent ID. An
// empty one is the only registered collector, if there is exactly one.
func (s *Server) resolveCollector(ctx context.Context, src api.LogSource) (string, error) {
	cs, err := s.store.ListLogCollectors(ctx)
	if err != nil {
		return "", err
	}
	want := src.Collector
	if want == "" {
		want = src.CollectorID
	}
	if want == "" {
		if len(cs) == 1 {
			return cs[0].AgentID, nil
		}
		if src.Enabled {
			return "", errors.New("name the collector (dbactl log collector set <host> first)")
		}
		return "", nil
	}
	for _, c := range cs {
		if c.Hostname == want || c.AgentID == want {
			return c.AgentID, nil
		}
	}
	return "", fmt.Errorf("%s is not a collector (dbactl log collector set %s)", want, want)
}

// handlePutLogSource: PUT /v1/log-sources/{name} (admin; audited log.source)
func (s *Server) handlePutLogSource(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var src api.LogSource
	if !readJSON(w, r, &src) {
		return
	}
	name := r.PathValue("name")
	if src.Name != "" && src.Name != name {
		writeErr(w, http.StatusBadRequest, "the name in the body is not the name in the path")
		return
	}
	src.Name = name
	old, err := s.store.GetLogSource(ctx, name)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.storeErr(w, err)
		return
	}
	if !o.canWriteSource(src) || (exists && !o.canWriteSource(old)) {
		what := "admin role in " + string(src.Env)
		if logCrossEnv(src.Kind) {
			what = "admin role in every env (" + src.Kind + " sources write to every env)"
		}
		writeErr(w, http.StatusForbidden, what+" required")
		return
	}
	id, err := s.resolveCollector(ctx, src)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	src.CollectorID, src.Collector = id, ""
	if u := src.Location.MSSQLAuditUser; u != "" && !mssqlLogin.MatchString(u) {
		writeErr(w, http.StatusBadRequest, "mssql_audit_user: letters, digits, . _ -")
		return
	}
	if err := src.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	src.UpdatedBy, src.UpdatedAt = o.User, s.now()
	if err := s.store.PutLogSource(ctx, src); err != nil {
		s.storeErr(w, err)
		return
	}
	s.forgetLogSources()
	detail := map[string]any{"source": src}
	if exists {
		detail["before"] = old
	}
	for _, e := range s.sourceEnvs(src) {
		s.audit(ctx, o.User, "log.source", name, e, detail)
	}
	l := []api.LogSource{src}
	_ = s.withCollectorNames(ctx, l)
	writeJSON(w, http.StatusOK, l[0])
}

// sourceEnvs are the envs whose audit log records a change of src.
func (s *Server) sourceEnvs(src api.LogSource) []api.Env {
	if logCrossEnv(src.Kind) {
		return allEnvs
	}
	return []api.Env{src.Env}
}

// handleDeleteLogSource: DELETE /v1/log-sources/{name} (admin). Positions go with it.
func (s *Server) handleDeleteLogSource(w http.ResponseWriter, r *http.Request) {
	src, ok := s.logSourceFor(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	if !o.canWriteSource(src) {
		writeErr(w, http.StatusForbidden, "admin role required")
		return
	}
	ctx := r.Context()
	if err := s.store.DeleteLogSource(ctx, src.Name); err != nil {
		s.storeErr(w, err)
		return
	}
	key := api.LogSourceKey(src.Kind, src.Name)
	for _, p := range []string{key + "/", key} {
		if err := s.store.DeleteLogCursors(ctx, p); err != nil {
			s.log.Error("log: delete cursors", "source", src.Name, "err", err)
		}
	}
	s.forgetLogSources()
	for _, e := range s.sourceEnvs(src) {
		s.audit(ctx, o.User, "log.source_delete", src.Name, e, map[string]any{"before": src})
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleListLogHostMap: GET /v1/log-host-map
func (s *Server) handleListLogHostMap(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	list, err := s.store.ListLogHostMap(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.LogHostMap{}
	for _, h := range list {
		if o.can(h.Env, api.RoleViewer) {
			out = append(out, h)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePutLogHostMap: PUT /v1/log-host-map/{hostname} (operator of the env; audited log.map)
func (s *Server) handlePutLogHostMap(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var h api.LogHostMap
	if !readJSON(w, r, &h) {
		return
	}
	host := r.PathValue("hostname")
	if h.Hostname != "" && h.Hostname != host {
		writeErr(w, http.StatusBadRequest, "the hostname in the body is not the one in the path")
		return
	}
	h.Hostname = host
	if err := h.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	old, err := s.store.GetLogHostMap(ctx, host)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.storeErr(w, err)
		return
	}
	if !o.can(h.Env, api.RoleOperator) || (exists && !o.can(old.Env, api.RoleOperator)) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s", h.Env))
		return
	}
	if a, err := s.store.GetAgentByHostname(ctx, host); err == nil {
		writeErr(w, http.StatusConflict, fmt.Sprintf("%s has a dba-agent (%s): its env and engines come from it", host, a.Env))
		return
	}
	h.UpdatedBy, h.UpdatedAt = o.User, s.now()
	if err := s.store.PutLogHostMap(ctx, h); err != nil {
		s.storeErr(w, err)
		return
	}
	detail := map[string]any{"map": h}
	if exists {
		detail["before"] = old
	}
	s.audit(ctx, o.User, "log.map", host, h.Env, detail)
	writeJSON(w, http.StatusOK, h)
}

// handleDeleteLogHostMap: DELETE /v1/log-host-map/{hostname} (operator of the env)
func (s *Server) handleDeleteLogHostMap(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	h, err := s.store.GetLogHostMap(ctx, r.PathValue("hostname"))
	if err != nil || !o.can(h.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no host map entry "+r.PathValue("hostname"))
		return
	}
	if !o.can(h.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(h.Env))
		return
	}
	if err := s.store.DeleteLogHostMap(ctx, h.Hostname); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "log.map_delete", h.Hostname, h.Env, map[string]any{"before": h})
	w.WriteHeader(http.StatusNoContent)
}

// handleListLogCollectors: GET /v1/log-collector
func (s *Server) handleListLogCollectors(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListLogCollectors(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if list == nil {
		list = []api.LogCollector{}
	}
	writeJSON(w, http.StatusOK, list)
}

// handlePutLogCollector: PUT /v1/log-collector {"hostname":…} (prod admin, 7.3; audited log.collector)
func (s *Server) handlePutLogCollector(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.LogCollector
	if !readJSON(w, r, &req) {
		return
	}
	if !o.can(api.EnvProd, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "admin role in prod required")
		return
	}
	ctx := r.Context()
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
		return
	}
	c := api.LogCollector{AgentID: a.ID, Hostname: a.Hostname, UpdatedBy: o.User, UpdatedAt: s.now()}
	if err := s.store.PutLogCollector(ctx, c); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "log.collector", a.Hostname, a.Env, map[string]any{"agent_id": a.ID})
	writeJSON(w, http.StatusOK, c)
}

// handleDeleteLogCollector: DELETE /v1/log-collector/{hostname} (prod admin). Sources it reads
// keep it until someone names another (no automatic hand-over, 7.3).
func (s *Server) handleDeleteLogCollector(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.can(api.EnvProd, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "admin role in prod required")
		return
	}
	ctx := r.Context()
	cs, err := s.store.ListLogCollectors(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for _, c := range cs {
		if c.Hostname == r.PathValue("hostname") {
			if err := s.store.DeleteLogCollector(ctx, c.AgentID); err != nil {
				s.storeErr(w, err)
				return
			}
			s.audit(ctx, o.User, "log.collector_delete", c.Hostname, api.EnvProd, map[string]any{"agent_id": c.AgentID})
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	writeErr(w, http.StatusNotFound, r.PathValue("hostname")+" is not a collector")
}

// remotePlan is the collector part of a's plan: nil when a reads no enabled source.
func (s *Server) remotePlan(ctx context.Context, a api.Agent) (*api.LogRemotePlan, error) {
	srcs, err := s.store.ListLogSources(ctx)
	if err != nil {
		return nil, err
	}
	rp := &api.LogRemotePlan{Sources: []api.LogSource{}, DatabasePrefix: s.cfg.Log.DatabasePrefix}
	for _, src := range srcs {
		if src.Enabled && src.CollectorID == a.ID {
			rp.Sources = append(rp.Sources, src)
		}
	}
	if len(rp.Sources) == 0 {
		return nil, nil
	}
	for _, src := range rp.Sources {
		key := api.LogSourceKey(src.Kind, src.Name)
		cs, err := s.store.ListLogCursors(ctx, key)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if c.Source == key || strings.HasPrefix(c.Source, key+"/") {
				if rp.Cursors == nil {
					rp.Cursors = map[string]json.RawMessage{}
				}
				rp.Cursors[c.Source] = c.Cursor
			}
		}
		if u := src.Location.MSSQLAuditUser; u != "" {
			pw, err := s.logSecret(ctx, logSecretMSSQL+src.Name)
			switch {
			case err == nil:
				if rp.Secrets == nil {
					rp.Secrets = map[string]string{}
				}
				rp.Secrets[src.Name] = pw
			case !errors.Is(err, store.ErrNotFound):
				return nil, err
			}
		}
	}
	if rp.Managed, rp.HostMap, err = s.logHosts(ctx); err != nil {
		return nil, err
	}
	return rp, nil
}

// logHosts are the registered servers (with their engines and local log sources) and the host
// map: what a collector needs to name EC2 and uploaded hosts (3.5.1).
func (s *Server) logHosts(ctx context.Context) ([]api.LogManagedHost, []api.LogHostMap, error) {
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, nil, err
	}
	pols, err := s.store.ListLogPolicies(ctx)
	if err != nil {
		return nil, nil, err
	}
	var managed []api.LogManagedHost
	on := map[[2]string][]string{}
	for _, p := range pols {
		if p.Enabled {
			on[[2]string{string(p.Env), p.Hostname}] = p.Sources
		}
	}
	for _, x := range agents {
		m := api.LogManagedHost{Hostname: strings.ToLower(x.Hostname), Env: x.Env, Sources: on[[2]string{string(x.Env), x.Hostname}]}
		if x.Inventory != nil {
			for _, in := range x.Inventory.Instances {
				if !slices.Contains(m.Engines, in.Engine) {
					m.Engines = append(m.Engines, in.Engine)
				}
			}
		}
		managed = append(managed, m)
	}
	hm, err := s.store.ListLogHostMap(ctx)
	if err != nil {
		return nil, nil, err
	}
	return managed, hm, nil
}

// handleCheckLogSource: POST /v1/log-sources/{name}/check sends a log_source_check job (7.4) for
// the source in the body to its collector. The same roles as saving it.
func (s *Server) handleCheckLogSource(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var src api.LogSource
	if !readJSON(w, r, &src) {
		return
	}
	src.Name = r.PathValue("name")
	if !o.canWriteSource(src) {
		writeErr(w, http.StatusForbidden, "the role that may save this source is required to check it")
		return
	}
	id, err := s.resolveCollector(ctx, src)
	if err == nil && id == "" {
		err = errors.New("name the collector (dbactl log collector set <host> first)")
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	src.CollectorID, src.Collector = id, ""
	if err := src.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a, err := s.store.GetAgent(ctx, id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	p := api.LogSourceCheckParams{Source: src}
	if p.Managed, p.HostMap, err = s.logHosts(ctx); err != nil {
		s.storeErr(w, err)
		return
	}
	params, err := json.Marshal(p)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.now()
	nb := now.Add(10 * time.Minute)
	j := api.Job{ID: newID("j-", now), Type: api.JobLogSourceCheck, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now, NotAfter: &nb}
	if err := s.store.CreateJob(ctx, j); err != nil {
		s.storeErr(w, err)
		return
	}
	s.notify.notify(a.ID)
	s.audit(ctx, o.User, "job.create", j.ID, a.Env, map[string]any{"type": j.Type, "host": a.Hostname, "source": src.Name})
	writeJSON(w, http.StatusCreated, j)
}

// handleBrowseLogSources: POST /v1/log-sources/browse sends a log_source_browse job (9 ②): the
// collector lists CloudWatch log groups or streams, or S3 prefixes and objects, with its own
// role, so the web form offers names to pick. The admin of the env, who may save such a source.
func (s *Server) handleBrowseLogSources(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var req api.LogBrowseRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !o.can(req.Env, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "admin role in "+string(req.Env)+" required")
		return
	}
	id, err := s.resolveCollector(ctx, api.LogSource{Collector: req.Collector, Enabled: true})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a, err := s.store.GetAgent(ctx, id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	req.Collector = ""
	params, err := json.Marshal(req)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.now()
	nb := now.Add(5 * time.Minute)
	j := api.Job{ID: newID("j-", now), Type: api.JobLogSourceBrowse, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now, NotAfter: &nb}
	if err := s.store.CreateJob(ctx, j); err != nil {
		s.storeErr(w, err)
		return
	}
	s.notify.notify(a.ID)
	s.audit(ctx, o.User, "job.create", j.ID, a.Env, map[string]any{"type": j.Type, "host": a.Hostname, "kind": req.Kind,
		"location": req.Location, "group": req.Group})
	writeJSON(w, http.StatusCreated, j)
}

// collectorSink is the sink of a collector (collector_sink, LA33): direct with ingest_collector,
// a database per row env, or the relay.
func (s *Server) collectorSink(ctx context.Context) (api.LogSink, error) {
	if s.cfg.Log.CollectorSink == api.LogSinkRelay {
		return api.LogSink{Kind: api.LogSinkRelay}, nil
	}
	sk := api.LogSink{Kind: api.LogSinkDirect, URL: s.cfg.Log.ClickHouseURL, User: "ingest_collector"}
	ca, err := s.relay.caPEM(s.cfg.Log.CAFile)
	if err != nil {
		s.log.Error("log: clickhouse ca", "err", err)
		sk.Note = "the controller cannot read log.ca_file"
	}
	sk.CAPEM = ca
	pw, err := s.logSecret(ctx, logSecretCollector)
	switch {
	case errors.Is(err, store.ErrNotFound):
		sk.Note = "no password: dbactl log secret set " + logSecretCollector
	case err != nil:
		return sk, err
	default:
		sk.Password = pw
	}
	return sk, nil
}

// remoteStatusOK says whether agent a may report the remote stream name: a source it collects.
// ok is false for a source handed over or deleted a moment ago; the entry is then dropped.
func remoteStatusOK(srcs map[string]api.LogSource, a api.Agent, name string) bool {
	kind, n, ok := api.LogRemoteSourceOf(name)
	if !ok {
		return false
	}
	src, found := srcs[n]
	return found && src.Kind == kind && src.CollectorID == a.ID
}
