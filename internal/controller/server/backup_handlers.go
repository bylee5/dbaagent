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
	case !api.BackupEngine(mf.Engine):
		writeErr(w, http.StatusBadRequest, "unknown engine")
		return
	case !strings.HasPrefix(mf.Prefix, "backups/"+string(a.Env)+"/"+a.Hostname+"/"):
		writeErr(w, http.StatusBadRequest, "prefix outside backups/<env>/<host>/")
		return
	case mf.Kind != "" && mf.Kind != api.BackupAuto && mf.Kind != api.BackupManual:
		writeErr(w, http.StatusBadRequest, "kind must be auto or manual")
		return
	}
	for _, c := range mf.Copies {
		if (c.Location != api.LocationS3 && c.Location != api.LocationLocal) || (c.Location == api.LocationLocal && !api.ValidLocalPath(c.Path)) {
			writeErr(w, http.StatusBadRequest, "copies: location s3 or local (with an absolute path)")
			return
		}
	}
	old, oldErr := s.store.GetBackup(r.Context(), b.ID)
	if oldErr == nil && old.AgentID != a.ID {
		writeErr(w, http.StatusConflict, "backup id recorded by another agent")
		return
	}
	// a report again (a local copy pruned or deleted, a copy to S3): the copies merge, the
	// job and the outcome stay
	if oldErr == nil {
		if old.Status == api.BackupDeleted {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if b.JobID == "" {
			b.JobID = old.JobID
		}
		if len(old.Manifest.Copies) > 0 || len(mf.Copies) > 0 {
			mf.Copies = mergeCopies(old.Manifest.CopiesOf(), mf.Copies)
		}
		if b.Status == api.BackupOK && old.Status == api.BackupFailed {
			// a failed backup's partial local copy deleted: it stays failed
			b.Status, b.Message, b.Manifest = old.Status, old.Message, mergedOld(old.Manifest, mf.Copies)
			mf = &b.Manifest
		} else if b.Message == "" {
			b.Message = old.Message
		}
	}
	if mf.Kind == api.BackupManual && b.JobID == "" {
		writeErr(w, http.StatusBadRequest, "a manual backup is taken by a job")
		return
	}
	b.AgentID, b.RecordedAt, b.VerifiedAt, b.DeletedAt = a.ID, s.now(), nil, nil
	b.Kind, b.CreatedBy, b.DeletedBy = mf.KindOf(), s.backupCreator(r.Context(), b), ""
	if err := s.store.PutBackup(r.Context(), b); err != nil {
		s.storeErr(w, err)
		return
	}
	if oldErr == nil && len(mf.Copies) > 0 && len(mf.LiveCopies()) == 0 {
		by := ""
		for _, c := range mf.CopiesOf() {
			by = c.DeletedBy
		}
		if err := s.store.MarkBackupDeleted(r.Context(), b.ID, s.now(), by); err != nil {
			s.storeErr(w, err)
			return
		}
		s.audit(r.Context(), by, "backup.delete", b.ID, a.Env, map[string]any{"host": a.Hostname, "kind": b.Kind, "copies": mf.Copies})
	}
	// failed jobs are alerted when the job fails; scheduled backups have no job
	if b.Status == api.BackupFailed && b.JobID == "" {
		s.alertHostAbout(a.Env, a.Hostname, a.Hostname+" "+mf.Engine, notify.Warning, kBackupFailed, "자동 DB백업이 실패했습니다.\n서버: %s (%s)\nDB백업: %s\n원인: %s", a.Hostname, mf.Engine, b.ID, b.Message)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.BackupFilter{Hostname: q.Get("host"), Env: api.Env(q.Get("env")), Engine: q.Get("engine"), Status: q.Get("status"), Kind: q.Get("kind")}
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

// mergedOld is a failed backup's manifest with the copies a later report gave.
func mergedOld(m api.Manifest, copies []api.ManifestCopy) api.Manifest {
	m.Copies = copies
	return m
}
