package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Backup storage (docs/backup-redesign.md 8): named S3 storages next to the agents' own bucket
// ("default", controller.yaml backup.*), and the copies of each backup. The agents reach every
// storage with their own credentials; the controller deletes S3 copies (D9) and asks the agent
// to delete local ones (backup_delete).

var storageNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// storageCache keeps the controller's clients of named storages.
type storageCache struct {
	mu sync.Mutex
	m  map[string]*s3store.Store
}

// defaultStorage is the builtin storage: the bucket of controller.yaml.
func (s *Server) defaultStorage() api.Storage {
	b := s.cfg.Backup
	return api.Storage{Name: api.DefaultStorage, Bucket: b.Bucket, Region: b.Region, Endpoint: b.Endpoint, Prefix: b.Prefix,
		SSE: b.SSE, KMSKey: b.KMSKey, Builtin: true, Note: "agent.yaml / controller.yaml backup.*"}
}

func validStorage(st api.Storage) error {
	switch {
	case !storageNameRe.MatchString(st.Name):
		return fmt.Errorf("name %q: lower-case letters, digits and -, starting with a letter", st.Name)
	case st.Name == api.DefaultStorage:
		return errors.New("default is the agents' own bucket (agent.yaml)")
	case st.Bucket == "":
		return errors.New("bucket is required")
	}
	return s3Config(st).Validate()
}

func s3Config(st api.Storage) s3store.Config {
	return s3store.Config{Bucket: st.Bucket, Region: st.Region, Endpoint: st.Endpoint, Prefix: st.Prefix, SSE: st.SSE, KMSKey: st.KMSKey}
}

// resolveStorage is the named storage for a job or the agents ("", default: nil, their bucket).
func (s *Server) resolveStorage(ctx context.Context, name string) (*api.Storage, error) {
	if name == "" || name == api.DefaultStorage {
		return nil, nil
	}
	st, err := s.store.GetStorage(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("no storage named %q", name)
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// storeOf opens the S3 store of a copy: the default bucket or a named storage.
func (s *Server) storeOf(ctx context.Context, c api.ManifestCopy) (*s3store.Store, error) {
	if c.Storage == "" {
		b, err := s.requireBucket(ctx)
		if err != nil {
			return nil, err
		}
		if c.Bucket != "" && c.Bucket != b.Bucket {
			return nil, fmt.Errorf("the copy is in bucket %s, not the default bucket %s", c.Bucket, b.Bucket)
		}
		return b, nil
	}
	st, err := s.store.GetStorage(ctx, c.Storage)
	if err != nil {
		return nil, fmt.Errorf("storage %s: %w", c.Storage, err)
	}
	cfg := s3Config(st)
	key, _ := json.Marshal(cfg)
	s.storages.mu.Lock()
	defer s.storages.mu.Unlock()
	if x := s.storages.m[string(key)]; x != nil {
		return x, nil
	}
	x, err := s3store.New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if s.storages.m == nil {
		s.storages.m = map[string]*s3store.Store{}
	}
	s.storages.m[string(key)] = x
	return x, nil
}

// SetStorageStore sets the client of a named storage (tests).
func (s *Server) SetStorageStore(st api.Storage, x *s3store.Store) {
	key, _ := json.Marshal(s3Config(st))
	s.storages.mu.Lock()
	defer s.storages.mu.Unlock()
	if s.storages.m == nil {
		s.storages.m = map[string]*s3store.Store{}
	}
	s.storages.m[string(key)] = x
}

// handleListStorages: GET /v1/storages (any role): the default bucket first.
func (s *Server) handleListStorages(w http.ResponseWriter, r *http.Request) {
	all, err := s.store.ListStorages(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Storage{}
	if b, _ := s.backupBucket(r.Context()); b != nil {
		d := s.defaultStorage()
		d.Bucket, d.Region, d.Endpoint = b.Bucket, b.Region, b.Endpoint
		out = append(out, d)
	}
	writeJSON(w, http.StatusOK, append(out, all...))
}

// adminEverywhere: storages are shared by every env, so changing one needs admin in each.
func (s *Server) adminEverywhere(o operator) bool {
	for _, e := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
		if !o.can(e, api.RoleAdmin) {
			return false
		}
	}
	return true
}

// handlePutStorage: PUT /v1/storages (admin in every env).
func (s *Server) handlePutStorage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !s.adminEverywhere(o) {
		writeErr(w, http.StatusForbidden, "admin role required in every env: storages are shared")
		return
	}
	var st api.Storage
	if !readJSON(w, r, &st) {
		return
	}
	st.Builtin = false
	if err := validStorage(st); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	old, _ := s.store.GetStorage(r.Context(), st.Name)
	st.UpdatedBy, st.UpdatedAt = o.User, s.now()
	if err := s.store.PutStorage(r.Context(), st); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "storage.put", st.Name, "", map[string]any{"storage": st, "before": old})
	writeJSON(w, http.StatusOK, st)
}

// handleDeleteStorage: DELETE /v1/storages/{name} (admin in every env), refused while settings
// or kept backups use it.
func (s *Server) handleDeleteStorage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	name := r.PathValue("name")
	if !s.adminEverywhere(o) {
		writeErr(w, http.StatusForbidden, "admin role required in every env: storages are shared")
		return
	}
	if _, err := s.store.GetStorage(ctx, name); err != nil {
		writeErr(w, http.StatusNotFound, "no such storage")
		return
	}
	pols, err := s.store.ListBackupPolicies(ctx, "")
	if err != nil {
		s.storeErr(w, err)
		return
	}
	var users []string
	for _, p := range pols {
		if p.Storage == name {
			users = append(users, p.Hostname+"/"+p.Engine)
		}
	}
	if len(users) > 0 {
		writeErr(w, http.StatusConflict, fmt.Sprintf("storage %s is in the settings of %s", name, strings.Join(users, ", ")))
		return
	}
	bs, err := s.store.ListBackups(ctx, store.BackupFilter{Status: api.BackupOK})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	n := 0
	for _, b := range bs {
		for _, c := range b.Manifest.LiveCopies() {
			if c.Location == api.LocationS3 && c.Storage == name {
				n++
			}
		}
	}
	if n > 0 {
		writeErr(w, http.StatusConflict, fmt.Sprintf("storage %s holds %d backup(s): delete them first", name, n))
		return
	}
	if err := s.store.DeleteStorage(ctx, name); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "storage.delete", name, "", nil)
	w.WriteHeader(http.StatusNoContent)
}

// ---------- job params ----------

// prepareStorageParams resolves the storage of backup_copy and storage_check jobs and checks the
// backup a backup_copy copies (on the job's host, with a local copy). a is the target.
func (s *Server) prepareStorageParams(ctx context.Context, jobType string, a api.Agent, params json.RawMessage) (json.RawMessage, error) {
	switch jobType {
	case policy.JobBackupCopy:
		var p api.BackupCopyParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, fmt.Errorf("backup_copy params: %w", err)
		}
		b, err := s.store.GetBackup(ctx, p.BackupID)
		if err != nil {
			return nil, fmt.Errorf("%w: backup %s not found", errNoBackup, p.BackupID)
		}
		if b.AgentID != a.ID || b.Status != api.BackupOK {
			return nil, fmt.Errorf("backup %s is not a successful backup of %s", p.BackupID, a.Hostname)
		}
		var local *api.ManifestCopy
		for _, c := range b.Manifest.LiveCopies() {
			if c.Location == api.LocationLocal {
				c := c
				local = &c
			}
			if c.Location == api.LocationS3 && (c.Storage == p.Storage || (p.Storage == api.DefaultStorage && c.Storage == "")) {
				return nil, fmt.Errorf("backup %s already has a copy in %s", p.BackupID, c.Name())
			}
		}
		if local == nil {
			return nil, fmt.Errorf("backup %s has no local copy to copy from", p.BackupID)
		}
		p.Engine, p.Path = b.Manifest.Engine, local.Path
		if p.Resolved, err = s.resolveStorage(ctx, p.Storage); err != nil {
			return nil, err
		}
		return json.Marshal(p)
	case policy.JobStorageCheck:
		var p api.StorageCheckParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, fmt.Errorf("storage_check params: %w", err)
		}
		var err error
		if p.Resolved, err = s.resolveStorage(ctx, p.Storage); err != nil {
			return nil, err
		}
		return json.Marshal(p)
	}
	return params, nil
}

// resolveBackupParams fills in the named storage of a backup job.
func (s *Server) resolveBackupParams(ctx context.Context, p *api.BackupParams) error {
	if err := p.CheckLocation(); err != nil {
		return err
	}
	if p.LocationOf() == api.LocationLocal {
		p.Storage, p.Resolved = "", nil
		return nil
	}
	var err error
	p.Resolved, err = s.resolveStorage(ctx, p.Storage)
	return err
}

// restoreCopy picks the copy of b a restore reads when the params name none: an S3 copy (the
// default bucket first), else the local one (on b's own host only).
func restoreCopy(b api.Backup, location, storage string) (api.ManifestCopy, error) {
	live := b.Manifest.LiveCopies()
	if len(live) == 0 {
		return api.ManifestCopy{}, fmt.Errorf("backup %s has no copy left", b.ID)
	}
	for _, c := range live {
		switch {
		case location == api.LocationLocal && c.Location == api.LocationLocal:
			return c, nil
		case location == api.LocationS3 && c.Location == api.LocationS3 && (c.Storage == storage || (storage == api.DefaultStorage && c.Storage == "")):
			return c, nil
		}
	}
	if location != "" {
		return api.ManifestCopy{}, fmt.Errorf("backup %s has no copy at %s %s", b.ID, location, storage)
	}
	best := live[0]
	for _, c := range live {
		if c.Location == api.LocationS3 && (best.Location != api.LocationS3 || (c.Storage == "" && best.Storage != "")) {
			best = c
		}
	}
	return best, nil
}

// fillRestoreSource sets the copy a restore or restore_test reads from.
func (s *Server) fillRestoreSource(ctx context.Context, b api.Backup, p *api.RestoreParams) error {
	c, err := restoreCopy(b, p.Location, p.Storage)
	if err != nil {
		return err
	}
	if c.Location == api.LocationLocal {
		p.Location, p.Storage, p.Resolved, p.LocalPath = api.LocationLocal, "", nil, c.Path
		return nil
	}
	if c.Storage == "" {
		// the default bucket: as before, so that another env's source access still works
		p.Location, p.Storage, p.Resolved, p.LocalPath = "", "", nil, ""
		return nil
	}
	p.Location, p.Storage, p.LocalPath = api.LocationS3, c.Storage, ""
	p.Resolved, err = s.resolveStorage(ctx, c.Storage)
	return err
}

// ---------- copies ----------

// mergeCopies is a backup's copies after an agent reports old again: copies the report does not
// name stay (the agent read an older manifest), the reported ones replace theirs.
func mergeCopies(old, reported []api.ManifestCopy) []api.ManifestCopy {
	out := append([]api.ManifestCopy(nil), old...)
	for _, r := range reported {
		found := false
		for i := range out {
			if out[i].Name() == r.Name() {
				if out[i].DeletedAt == nil || r.DeletedAt != nil {
					out[i] = r
				}
				found = true
			}
		}
		if !found {
			out = append(out, r)
		}
	}
	return out
}

// deleteS3Copies deletes the live S3 copies of b that pick selects (manifest first, so that a
// half-deleted copy is never restored) and records them deleted; b is marked deleted when no
// copy is left. It returns the updated record.
func (s *Server) deleteS3Copies(ctx context.Context, b api.Backup, by string, pick func(api.ManifestCopy) bool) (api.Backup, int, error) {
	m := b.Manifest
	prefix := m.Prefix
	if !strings.HasPrefix(prefix, fmt.Sprintf("backups/%s/%s/", m.Env, m.Hostname)) || !strings.HasSuffix(prefix, "/"+b.ID+"/") {
		return b, 0, fmt.Errorf("refusing to delete unexpected prefix %q", prefix)
	}
	copies := append([]api.ManifestCopy(nil), m.CopiesOf()...)
	objects := 0
	at := s.now().UTC()
	for i, c := range copies {
		if c.Location != api.LocationS3 || c.DeletedAt != nil || (pick != nil && !pick(c)) {
			continue
		}
		st, err := s.storeOf(ctx, c)
		if err != nil {
			return b, objects, err
		}
		if err := st.Delete(ctx, []string{prefix + "manifest.json"}); err != nil {
			return b, objects, err
		}
		objs, err := st.List(ctx, prefix)
		if err != nil {
			return b, objects, err
		}
		keys := make([]string, len(objs))
		for k, o := range objs {
			keys[k] = o.Key
		}
		if err := st.Delete(ctx, keys); err != nil {
			return b, objects, err
		}
		objects += len(keys) + 1
		copies[i].DeletedAt, copies[i].DeletedBy = &at, by
	}
	b.Manifest.Copies = copies
	if len(b.Manifest.LiveCopies()) == 0 {
		if err := s.store.PutBackup(ctx, b); err != nil {
			return b, objects, err
		}
		if err := s.store.MarkBackupDeleted(ctx, b.ID, s.now(), by); err != nil {
			return b, objects, err
		}
		b.Status, b.DeletedBy = api.BackupDeleted, by
		return b, objects, nil
	}
	return b, objects, s.store.PutBackup(ctx, b)
}

// handleCopyBackup copies a local backup to S3: POST /v1/backups/{id}/copy {"storage": ""}
// creates a backup_copy job on the backup's host.
func (s *Server) handleCopyBackup(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	b, err := s.store.GetBackup(ctx, r.PathValue("id"))
	if err != nil || !o.can(b.Manifest.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	if !o.can(b.Manifest.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s", b.Manifest.Env))
		return
	}
	var req struct {
		Storage string `json:"storage"`
	}
	if r.ContentLength != 0 && !readJSON(w, r, &req) {
		return
	}
	a, err := s.store.GetAgent(ctx, b.AgentID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.BackupCopyParams{BackupID: b.ID, Storage: req.Storage})
	params, err := s.prepareStorageParams(ctx, policy.JobBackupCopy, a, raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	j, err := s.createInternalJob(ctx, a, policy.JobBackupCopy, params, o.User)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, j)
}

// createInternalJob creates a job the controller decided on (after its own checks).
func (s *Server) createInternalJob(ctx context.Context, a api.Agent, jobType string, params json.RawMessage, by string) (api.Job, error) {
	now := s.now()
	j := api.Job{ID: newID("j-", now), Type: jobType, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: by, CreatedAt: now}
	if err := s.store.CreateJob(ctx, j); err != nil {
		return j, err
	}
	s.notify.notify(a.ID)
	s.audit(ctx, by, "job.create", j.ID, a.Env, map[string]any{"type": j.Type, "host": a.Hostname, "params": j.Params})
	return j, nil
}

// localDeleteJob asks the agent of b to delete its live local copies.
func (s *Server) localDeleteJob(ctx context.Context, bs []api.Backup, by string) ([]api.Job, error) {
	byAgent := map[string][]api.BackupRef{}
	for _, b := range bs {
		for _, c := range b.Manifest.LiveCopies() {
			if c.Location == api.LocationLocal {
				byAgent[b.AgentID] = append(byAgent[b.AgentID], api.BackupRef{ID: b.ID, Engine: b.Manifest.Engine, Path: c.Path})
			}
		}
	}
	var out []api.Job
	for id, refs := range byAgent {
		a, err := s.store.GetAgent(ctx, id)
		if err != nil {
			return out, err
		}
		params, _ := json.Marshal(api.BackupDeleteParams{Backups: refs, By: by})
		j, err := s.createInternalJob(ctx, a, policy.JobBackupDelete, params, by)
		if err != nil {
			return out, err
		}
		out = append(out, j)
	}
	return out, nil
}

// usageSnapshot records what each copy location holds today (the storage page's trend).
func (s *Server) usageSnapshot(ctx context.Context, all []api.Backup) error {
	type key struct{ target, host, engine string }
	rows := map[key]*api.StorageUsage{}
	for _, b := range all {
		if b.Status != api.BackupOK {
			continue
		}
		for _, c := range b.Manifest.LiveCopies() {
			k := key{c.Name(), b.Manifest.Hostname, b.Manifest.Engine}
			r := rows[k]
			if r == nil {
				r = &api.StorageUsage{Target: k.target, Hostname: k.host, Engine: k.engine, Env: b.Manifest.Env}
				rows[k] = r
			}
			r.Backups++
			r.Bytes += b.Manifest.StoredBytes
		}
	}
	out := make([]api.StorageUsage, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	return s.store.PutStorageUsage(ctx, s.now().In(kstZone).Format("2006-01-02"), out)
}
