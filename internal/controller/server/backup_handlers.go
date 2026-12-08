package server

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Backup records (DESIGN 8). Agents report every attempt, whether a job or their own schedule
// (D5) ran it; operators list them and pick one to restore.

var backupIDRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{6,16}$`)

func (s *Server) handleAgentPutBackup(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var b api.Backup
	if !readJSON(w, r, &b) {
		return
	}
	mf := &b.Manifest
	switch {
	case !backupIDRe.MatchString(b.ID) || mf.BackupID != b.ID:
		writeErr(w, http.StatusBadRequest, "invalid backup id")
		return
	case mf.Hostname != a.Hostname || mf.Env != a.Env:
		writeErr(w, http.StatusForbidden, "a backup can only be recorded for the agent's own host and env")
		return
	case b.Status != api.BackupOK && b.Status != api.BackupFailed:
		writeErr(w, http.StatusBadRequest, "status must be ok or failed")
		return
	case mf.Engine != api.EngineMySQL && mf.Engine != api.EngineMongoDB:
		writeErr(w, http.StatusBadRequest, "unknown engine")
		return
	case !strings.HasPrefix(mf.Prefix, "backups/"+string(a.Env)+"/"+a.Hostname+"/"):
		writeErr(w, http.StatusBadRequest, "prefix outside backups/<env>/<host>/")
		return
	}
	if old, err := s.store.GetBackup(r.Context(), b.ID); err == nil && old.AgentID != a.ID {
		writeErr(w, http.StatusConflict, "backup id recorded by another agent")
		return
	}
	b.AgentID, b.RecordedAt, b.VerifiedAt, b.DeletedAt = a.ID, s.now(), nil, nil
	if err := s.store.PutBackup(r.Context(), b); err != nil {
		s.storeErr(w, err)
		return
	}
	// failed jobs are alerted when the job fails; scheduled backups have no job
	if b.Status == api.BackupFailed && b.JobID == "" {
		s.alert(a.Env, notify.Warning, "scheduled %s backup %s failed on %s: %s", mf.Engine, b.ID, a.Hostname, b.Message)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.BackupFilter{Hostname: q.Get("host"), Env: api.Env(q.Get("env")), Engine: q.Get("engine"), Status: q.Get("status")}
	if f.Env != "" && !f.Env.Valid() {
		writeErr(w, http.StatusBadRequest, "invalid env")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "invalid limit")
			return
		}
		f.Limit = n
	}
	all, err := s.store.ListBackups(r.Context(), f)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Backup{}
	for _, b := range all {
		if o.can(b.Manifest.Env, api.RoleViewer) {
			out = append(out, b)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetBackup(w http.ResponseWriter, r *http.Request) {
	b, err := s.store.GetBackup(r.Context(), r.PathValue("id"))
	if err != nil || !opFrom(r).can(b.Manifest.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	writeJSON(w, http.StatusOK, b)
}
