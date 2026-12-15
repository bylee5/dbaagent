package bstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Jobs are the storage jobs of an agent (docs/backup-redesign.md 8): backup_delete,
// backup_copy and storage_check. They do not touch the database server.
type Jobs struct {
	Stores *Opener
	Env    api.Env
	Host   string
	// Record sends a backup record to the controller (the copies changed).
	Record func(b api.Backup)
	Now    func() time.Time
}

func (j Jobs) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

var backupIDRE = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{6,16}$`)

func validEngine(e string) bool { return e == api.EngineMySQL || e == api.EngineMongoDB }

// ---------- backup_delete ----------

// Delete deletes the local copies of backups.
type Delete struct{ Jobs }

func (h Delete) parse(j api.Job) (api.BackupDeleteParams, error) {
	var p api.BackupDeleteParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if len(p.Backups) == 0 {
		return p, errors.New("params.backups is empty")
	}
	for _, b := range p.Backups {
		if !backupIDRE.MatchString(b.ID) || !validEngine(b.Engine) {
			return p, fmt.Errorf("invalid backup %q (%s)", b.ID, b.Engine)
		}
		if _, err := h.Stores.Local(b.Path); err != nil {
			return p, err
		}
	}
	if p.By == "" {
		p.By = AgentUser
	}
	return p, nil
}

func (h Delete) Precheck(_ context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := h.parse(j)
	return err
}

func (h Delete) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	var res api.BackupDeleteResult
	for i, b := range p.Backups {
		local, err := h.Stores.Local(b.Path)
		if err != nil {
			return nil, err
		}
		prefix := Prefix(h.Env, h.Host, b.Engine, b.ID)
		raw, err := local.Get(ctx, prefix+"manifest.json")
		objs, lerr := local.List(ctx, prefix)
		if lerr != nil {
			return nil, lerr
		}
		var m api.Manifest
		switch {
		case err == nil:
			if json.Unmarshal(raw, &m) != nil || m.BackupID != b.ID {
				return nil, fmt.Errorf("%s: the local manifest does not describe this backup", b.ID)
			}
		case errors.Is(err, s3store.ErrNotFound) && len(objs) == 0:
			res.Missing = append(res.Missing, b.ID)
		case errors.Is(err, s3store.ErrNotFound):
			// a half-written or half-deleted backup: its objects go too
			m = api.Manifest{BackupID: b.ID, Env: h.Env, Hostname: h.Host, Engine: b.Engine, Prefix: prefix}
		default:
			return nil, err
		}
		for _, o := range objs {
			res.Bytes += o.Size
		}
		if err := deleteLocal(ctx, local, prefix); err != nil {
			return nil, err
		}
		if m.BackupID != "" {
			res.Deleted = append(res.Deleted, b.ID)
		}
		prog(fmt.Sprintf("deleted the local copy of %s (%d/%d)", b.ID, i+1, len(p.Backups)), float64(i+1)/float64(len(p.Backups)))
		if h.Record != nil {
			m.Prefix = prefix
			h.Record(api.Backup{ID: b.ID, Status: api.BackupOK, Manifest: markDeleted(m, local.Dir(), h.now(), p.By)})
		}
	}
	return json.Marshal(res)
}

func (h Delete) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// ---------- backup_copy ----------

// CopyJob copies a local backup to S3.
type CopyJob struct{ Jobs }

func (h CopyJob) parse(j api.Job) (api.BackupCopyParams, error) {
	var p api.BackupCopyParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if !backupIDRE.MatchString(p.BackupID) || !validEngine(p.Engine) {
		return p, fmt.Errorf("invalid backup %q (%s)", p.BackupID, p.Engine)
	}
	return p, nil
}

func (h CopyJob) open(ctx context.Context, p api.BackupCopyParams) (*s3store.Store, *s3store.Store, api.Manifest, error) {
	var m api.Manifest
	local, err := h.Stores.Local(p.Path)
	if err != nil {
		return nil, nil, m, err
	}
	prefix := Prefix(h.Env, h.Host, p.Engine, p.BackupID)
	raw, err := local.Get(ctx, prefix+"manifest.json")
	if err != nil {
		return nil, nil, m, fmt.Errorf("no local copy of %s under %s: %w", p.BackupID, local.Dir(), err)
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.Prefix != prefix {
		return nil, nil, m, fmt.Errorf("%s: the local manifest does not describe this backup", p.BackupID)
	}
	to, err := h.Stores.S3(ctx, p.Resolved)
	return local, to, m, err
}

func (h CopyJob) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := h.parse(j)
	if err != nil {
		return err
	}
	_, _, _, err = h.open(ctx, p)
	return err
}

func (h CopyJob) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	local, to, m, err := h.open(ctx, p)
	if err != nil {
		return nil, err
	}
	prog(fmt.Sprintf("copying %s from %s to %s", p.BackupID, local.Dir(), to), 0.1)
	n, err := s3store.Copy(ctx, local, to, m.Prefix)
	if err != nil {
		return nil, err
	}
	c := s3Copy(to, p.Resolved)
	cs := []api.ManifestCopy{}
	for _, x := range m.Copies {
		if x.Name() != c.Name() {
			cs = append(cs, x)
		}
	}
	m.Copies = append(cs, c)
	if m.Bucket == "" {
		m.Bucket = to.Bucket
	}
	if h.Record != nil {
		h.Record(api.Backup{ID: m.BackupID, Status: api.BackupOK, Manifest: m})
	}
	prog(fmt.Sprintf("copied %d bytes", n), 1)
	return json.Marshal(api.BackupCopyResult{BackupID: m.BackupID, Target: to.String() + m.Prefix, Bytes: n})
}

func (h CopyJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// ---------- storage_check ----------

// Check writes, reads and (locally) deletes a small object.
type Check struct{ Jobs }

func (h Check) open(ctx context.Context, j api.Job) (*s3store.Store, error) {
	var p api.StorageCheckParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	switch p.Location {
	case api.LocationLocal:
		return h.Stores.Local(p.LocalPath)
	case api.LocationS3, "":
		return h.Stores.S3(ctx, p.Resolved)
	}
	return nil, fmt.Errorf("location must be %s or %s", api.LocationS3, api.LocationLocal)
}

func (h Check) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := h.open(ctx, j)
	return err
}

func (h Check) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	st, err := h.open(ctx, j)
	if err != nil {
		return nil, err
	}
	start := h.now()
	res := api.StorageCheckResult{Target: st.String()}
	// the agent cannot delete from S3 (D9): the probe is overwritten each time
	key := fmt.Sprintf("probe/%s/%s", h.Env, h.Host)
	body := []byte(start.UTC().Format(time.RFC3339Nano))
	if err := st.PutBytes(ctx, key, body); err != nil {
		return nil, fmt.Errorf("writing %s: %w", key, err)
	}
	res.Writable = true
	got, err := st.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	if string(got) != string(body) {
		return nil, fmt.Errorf("reading %s: got other bytes than written", key)
	}
	res.Readable = true
	if st.Local() {
		_ = st.Delete(ctx, []string{key})
		res.FreeBytes, _ = st.FreeBytes()
	}
	res.Millis = h.now().Sub(start).Milliseconds()
	prog(fmt.Sprintf("%s: write and read ok in %d ms", res.Target, res.Millis), 1)
	return json.Marshal(res)
}

func (h Check) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
