package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Manual backups (docs/backup-redesign.md 3): a backup job is manual, says why it was taken,
// has no retention and stays until someone deletes it.

// errNoNote refuses a manual backup without a note.
var errNoNote = errors.New("params.note is required for a manual backup: say why it is taken")

// prepareBackup checks a backup job's params: always manual and full, logical unless physical
// is asked for, a note of at most 500 characters.
func prepareBackup(params json.RawMessage) (json.RawMessage, api.BackupParams, error) {
	var p api.BackupParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, p, fmt.Errorf("backup params: %w", err)
		}
	}
	if err := p.CheckMethod(); err != nil {
		return nil, p, err
	}
	if err := p.CheckManual(); err != nil {
		return nil, p, err
	}
	p.Kind, p.Note = api.BackupManual, strings.TrimSpace(p.Note)
	if utf8.RuneCountInString(p.Note) > 500 {
		return nil, p, errors.New("params.note: at most 500 characters")
	}
	out, err := json.Marshal(p)
	return out, p, err
}

// backupCreator is who ran the job that took b, for manual backups.
func (s *Server) backupCreator(ctx context.Context, b api.Backup) string {
	if b.JobID == "" {
		return ""
	}
	j, err := s.store.GetJob(ctx, b.JobID)
	if err != nil {
		return ""
	}
	return j.CreatedBy
}

// handleDeleteBackup deletes a backup: DELETE /v1/backups/{id}. A manual backup needs operator
// in its env (admin in prod); an automatic one, which retention normally deletes, needs admin
// (docs/backup-redesign.md D4, D5).
func (s *Server) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	b, err := s.store.GetBackup(ctx, r.PathValue("id"))
	if err != nil || !o.can(b.Manifest.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	need := deleteRole(b)
	switch {
	case !o.can(b.Manifest.Env, need):
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s to delete this backup", need, b.Manifest.Env))
		return
	case b.Status == api.BackupDeleted:
		writeErr(w, http.StatusConflict, "already deleted")
		return
	}
	// S3 copies here (D9); local copies by the agent, which reports them deleted
	got, objects, err := s.deleteS3Copies(ctx, b, o.User, nil)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "no such backup")
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	status := http.StatusOK
	var jobIDs []string
	if got.Status != api.BackupDeleted && got.Manifest.HasLive(api.LocationLocal) {
		jobs, err := s.localDeleteJob(ctx, []api.Backup{got}, o.User)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		for _, j := range jobs {
			jobIDs = append(jobIDs, j.ID)
		}
		status = http.StatusAccepted
		w.Header().Set("X-Job-ID", strings.Join(jobIDs, ","))
	}
	s.audit(ctx, o.User, "backup.delete", b.ID, b.Manifest.Env, map[string]any{"host": b.Manifest.Hostname, "status": b.Status,
		"kind": b.Kind, "objects": objects, "local_jobs": jobIDs})
	writeJSON(w, status, got)
}

// deleteRole is the role deleting b needs: operator for a manual backup, admin for a manual
// one in prod and for any automatic one.
func deleteRole(b api.Backup) api.Role {
	if b.Kind == api.BackupManual && b.Manifest.Env != api.EnvProd {
		return api.RoleOperator
	}
	return api.RoleAdmin
}

// scheduleNote gives a scheduled backup job the schedule's name as its note when it has none.
func scheduleNote(params json.RawMessage, name string) (json.RawMessage, error) {
	var p api.BackupParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.Note == "" {
		p.Note = "스케줄 " + name
	}
	return json.Marshal(p)
}
