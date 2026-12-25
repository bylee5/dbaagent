package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// handleConfRestore: POST /v1/conf/restores writes a file back from one of its copies
// (docs/conf-backup-redesign.md 13). A manual file backup "복원 전: <key>" is made for the file as
// it is now, and the conf_restore job copies the file into it before writing.
func (s *Server) handleConfRestore(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var req api.ConfRestoreRequest
	if !readJSON(w, r, &req) {
		return
	}
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil || !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
		return
	}
	need, err := policy.ForJob(policy.JobConfRestore, a.Env, nil)
	if err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	if !o.can(a.Env, need.MinRole) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s to restore a file", need.MinRole, a.Env))
		return
	}
	if need.NeedConfirm && req.Confirm != a.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("restoring a file on %s (%s) requires --confirm %s", a.Hostname, a.Env, a.Hostname))
		return
	}
	own := configfile.HostConfPrefix(string(a.Env), a.Hostname)
	legacy := fmt.Sprintf("backups/%s/%s/", a.Env, a.Hostname) // engine copies: <engine>/config/
	if req.Key == "" || !strings.HasPrefix(req.Key, legacy) || !strings.Contains(req.Key, "/history/") {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("key: not a file copy of %s (under %s or %s<engine>/config/)", a.Hostname, own, legacy))
		return
	}
	if c, err := s.store.GetConfCopy(ctx, req.Key); err == nil && c.DeletedAt != nil {
		writeErr(w, http.StatusBadRequest, req.Key+" was deleted")
		return
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.storeErr(w, err)
		return
	}
	snap, err := s.readConfCopy(ctx, req.Key)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read the copy: "+err.Error())
		return
	}
	if snap.SHA256 == "" || snap.Change == api.ConfigDeleted {
		writeErr(w, http.StatusBadRequest, req.Key+" records the file as deleted: nothing to write")
		return
	}
	if snap.Engine == configfile.MSSQL {
		writeErr(w, http.StatusBadRequest, "the SQL Server settings are not a file: change them with sp_configure (docs/windows-mssql.md 5.4)")
		return
	}
	pkg := snap.Package
	if pkg == "" {
		pkg = snap.Engine
	}
	path := snap.Path
	if path == "" {
		path = confEnginePath(snap.Engine)
	}
	unit := ""
	if req.Restart {
		if unit = catalog.RestartUnit(pkg); unit == "" {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s has no service to restart (package %s): restore it without restart", path, pkg))
			return
		}
	}
	now := s.now()
	cs := api.ConfSet{ID: newID("cb-", now), Env: a.Env, Hostname: a.Hostname, Note: "복원 전: " + req.Key,
		JobID: newID("j-", now), CreatedBy: o.User, CreatedAt: now}
	params, _ := json.Marshal(api.ConfRestoreParams{Key: req.Key, Path: snap.Path, Engine: snap.Engine, Package: pkg,
		SHA256: snap.SHA256, Content: snap.Content, Restart: req.Restart, SetID: cs.ID})
	if err := s.store.CreateConfSet(ctx, cs); err != nil {
		s.storeErr(w, err)
		return
	}
	j := api.Job{ID: cs.JobID, Type: policy.JobConfRestore, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now}
	if err := s.store.CreateJob(ctx, j); err != nil {
		_ = s.store.MarkConfSetDeleted(ctx, cs.ID, o.User, now)
		s.storeErr(w, err)
		return
	}
	s.notify.notify(a.ID)
	s.audit(ctx, o.User, "conf.restore", req.Key, a.Env, map[string]any{"host": a.Hostname, "path": path,
		"restart": req.Restart, "unit": unit, "job_id": j.ID, "set_id": cs.ID})
	w.Header().Set("X-Job-ID", j.ID)
	writeJSON(w, http.StatusCreated, j)
}

// confEnginePath is the path of an engine's server file, for older copies that do not record it.
func confEnginePath(engine string) string {
	for _, f := range catalog.ConfFiles {
		if f.Engine == engine && engine != "" {
			return f.Path
		}
	}
	return ""
}
