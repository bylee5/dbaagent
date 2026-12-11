package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// datadog-agent (docs/package-view.md 2.2): one API key in the vault for every env, handed to
// an agent only while it runs a datadog-agent install or update job.

const (
	datadogKeyName = "datadog.api_key"
	datadogProgram = "datadog-agent"
)

// datadogKey returns the API key; ErrNotFound when none is set.
func (s *Server) datadogKey(ctx context.Context) (string, int, error) {
	r, err := s.store.GetGlobalSecret(ctx, datadogKeyName, 0)
	if err != nil {
		return "", 0, err
	}
	plain, err := s.vault.Open(r.KeyID, secretAAD("", r.Name, r.Version), r.WrappedDEK, r.Ciphertext)
	if err != nil {
		return "", 0, err
	}
	return string(plain), r.Version, nil
}

func (s *Server) handleDatadogStatus(w http.ResponseWriter, r *http.Request) {
	st := api.DatadogStatus{Site: s.cfg.Datadog.Site}
	rec, err := s.store.GetGlobalSecret(r.Context(), datadogKeyName, 0)
	switch {
	case err == nil:
		at := rec.CreatedAt
		st.KeySet, st.Version, st.SetBy, st.SetAt = true, rec.Version, rec.CreatedBy, &at
	case !errors.Is(err, store.ErrNotFound):
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleSetDatadogKey stores a new version of the API key: it is used by every env, so it
// takes an admin of every env. The key is never logged or returned.
func (s *Server) handleSetDatadogKey(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	var req api.PutSecretRequest
	if !readJSON(w, r, &req) {
		return
	}
	key := strings.TrimSpace(req.Value)
	if len(key) < 16 || len(key) > 128 || strings.ContainsAny(key, " \t\r\n\"'\\") {
		writeErr(w, http.StatusBadRequest, "the API key must be 16-128 characters without spaces or quotes")
		return
	}
	ctx := r.Context()
	v, err := s.store.PutGlobalSecret(ctx, datadogKeyName, o.User, s.now(), func(v int) (string, []byte, []byte, error) {
		return s.vault.Seal(secretAAD("", datadogKeyName, v), []byte(key))
	})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for _, e := range allEnvs {
		s.audit(ctx, o.User, "datadog.key_set", datadogKeyName, e, map[string]int{"version": v})
	}
	s.handleDatadogStatus(w, r)
}

// datadogJob reports whether j is a datadog-agent install or update the agent is running.
func datadogJob(j api.Job, agentID string) error {
	if j.AgentID != agentID {
		return errors.New("job belongs to another agent")
	}
	if j.Type != policy.JobExporterInstall && j.Type != policy.JobExporterUpdate {
		return fmt.Errorf("a %s job gets no Datadog configuration", j.Type)
	}
	var p api.ExporterParams
	if err := json.Unmarshal(j.Params, &p); err != nil || p.Exporter != datadogProgram {
		return errors.New("the job does not install datadog-agent")
	}
	switch j.State {
	case api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck:
		return nil
	}
	return fmt.Errorf("job %s is %s", j.ID, j.State)
}

// handleAgentDatadog gives the agent running a datadog-agent install or update what it
// writes to datadog.yaml.
func (s *Server) handleAgentDatadog(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	ctx := r.Context()
	j, err := s.store.GetJob(ctx, r.PathValue("job_id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if err := datadogJob(j, a.ID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	key, v, err := s.datadogKey(ctx)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no Datadog API key (dbactl datadog key set)")
		return
	}
	if err != nil {
		s.secretErr(w, err)
		return
	}
	s.audit(ctx, "agent:"+a.Hostname, "datadog.key_fetch", j.ID, a.Env, map[string]int{"version": v})
	writeJSON(w, http.StatusOK, api.DatadogConfig{APIKey: key, Site: s.cfg.Datadog.Site, Hostname: a.Hostname,
		Tags: []string{"env:" + string(a.Env), "managed_by:dba-agent"}})
}

// datadogBlocks are the reasons a change cannot install datadog-agent: without a key the
// service would not start.
func (s *Server) datadogBlocks(ctx context.Context, items []api.ChangeItem) []string {
	for _, it := range items {
		if it.Program == datadogProgram && it.Action == api.ActionInstall {
			if _, err := s.store.GetGlobalSecret(ctx, datadogKeyName, 0); errors.Is(err, store.ErrNotFound) {
				return []string{"Datadog API 키가 없습니다 (dbactl datadog key set)"}
			}
		}
	}
	return nil
}
