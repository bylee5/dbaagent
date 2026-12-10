package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// sourceURLTTL bounds each presigned GET. The agent asks again for every object it opens, so a
// restore that takes a day never holds a URL longer than this (DESIGN 3.4).
const sourceURLTTL = time.Hour

// sourcePrefix returns the bucket prefix a restore job may read through the controller: the
// source host's backups and shipped logs of the job's engine. Only while the agent runs it.
func sourcePrefix(j api.Job, agentID string) (string, error) {
	if j.AgentID != agentID {
		return "", errors.New("job belongs to another agent")
	}
	if j.Type != policy.JobRestore && j.Type != policy.JobRestoreTest {
		return "", fmt.Errorf("a %s job reads no backup", j.Type)
	}
	switch j.State {
	case api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck:
	default:
		return "", fmt.Errorf("job %s is %s", j.ID, j.State)
	}
	var p struct {
		Engine     string  `json:"engine"`
		SourceHost string  `json:"source_host"`
		SourceEnv  api.Env `json:"source_env"`
	}
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return "", fmt.Errorf("job params: %w", err)
	}
	if p.SourceEnv == "" {
		p.SourceEnv = j.Env
	}
	if !p.SourceEnv.Valid() || !hostnameRe.MatchString(p.SourceHost) || strings.Contains(p.SourceHost, "..") ||
		(p.Engine != api.EngineMySQL && p.Engine != api.EngineMongoDB) {
		return "", errors.New("job params name no source backup")
	}
	return "backups/" + string(p.SourceEnv) + "/" + p.SourceHost + "/" + p.Engine + "/", nil
}

// sourceJob checks the request against the job and returns the allowed prefix; it writes the
// error response itself. The first grant of a job is audited.
func (s *Server) sourceJob(w http.ResponseWriter, r *http.Request, want string) (string, bool) {
	a := agentFrom(r)
	ctx := r.Context()
	j, err := s.store.GetJob(ctx, r.PathValue("job_id"))
	if err != nil {
		s.storeErr(w, err)
		return "", false
	}
	prefix, err := sourcePrefix(j, a.ID)
	if err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return "", false
	}
	if !strings.HasPrefix(want, prefix) || strings.Contains(want, "..") {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("job %s may read %s only", j.ID, prefix))
		return "", false
	}
	if _, seen := s.sourceGrants.LoadOrStore(j.ID, true); !seen {
		s.audit(ctx, "agent:"+a.Hostname, "source.grant", j.ID, a.Env, map[string]any{"type": j.Type, "prefix": prefix})
	}
	return prefix, true
}

func (s *Server) handleAgentSourceObjects(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	if _, ok := s.sourceJob(w, r, prefix); !ok {
		return
	}
	bucket, err := s.requireBucket(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	objs, next, err := bucket.ListPage(r.Context(), prefix, r.URL.Query().Get("after"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := api.SourceList{Objects: make([]api.SourceObject, 0, len(objs)), Next: next}
	for _, o := range objs {
		out.Objects = append(out.Objects, api.SourceObject{Key: o.Key, Size: o.Size, LastModified: o.LastModified})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAgentSourceURL(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if _, ok := s.sourceJob(w, r, key); !ok {
		return
	}
	bucket, err := s.requireBucket(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	u, err := bucket.Presign(r.Context(), key, sourceURLTTL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, api.SourceURL{URL: u, Expires: s.now().Add(sourceURLTTL)})
}
