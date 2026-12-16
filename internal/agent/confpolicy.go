package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// confPolicy is the server's conf backup policy (docs/conf-backup-redesign.md 5.4): fetched from
// the controller every minute and kept on disk, so conf backups go on while the controller is
// down. With no policy ever fetched it is off.
type confPolicy struct {
	env   api.Env
	host  string
	file  string
	fetch func(ctx context.Context) (api.ConfPolicy, error)
	log   *slog.Logger

	mu     sync.Mutex
	loaded bool
	p      api.ConfPolicy
}

func (c *confPolicy) Get() api.ConfPolicy {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded {
		c.loaded = true
		c.p = api.DefaultConfPolicy(c.env, c.host)
		if b, err := os.ReadFile(c.file); err == nil {
			var p api.ConfPolicy
			if json.Unmarshal(b, &p) == nil {
				c.p = p
			}
		}
	}
	return c.p
}

func (c *confPolicy) update(ctx context.Context) {
	p, err := c.fetch(ctx)
	if err != nil {
		c.log.Debug("conf policy fetch", "err", err)
		return
	}
	old := c.Get()
	c.mu.Lock()
	defer c.mu.Unlock()
	a, _ := json.Marshal(old)
	b, _ := json.Marshal(p)
	if string(a) == string(b) {
		return
	}
	c.p = p
	if os.WriteFile(c.file+".tmp", b, 0o600) == nil {
		_ = os.Rename(c.file+".tmp", c.file)
	}
	c.log.Info("conf policy", "enabled", p.Enabled, "interval_min", p.IntervalMin, "keep_days", p.KeepDays, "keep_min", p.KeepMin)
}

func (c *confPolicy) loop(ctx context.Context) {
	c.Get()
	for {
		c.update(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func confPolicyFile(stateDir string) string { return filepath.Join(stateDir, "conf-policy.json") }

// confBackupJob takes a manual conf backup: every watched file copied into the job's set.
type confBackupJob struct{ w *configwatch.Watcher }

func (h confBackupJob) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	var p api.ConfBackupParams
	if err := json.Unmarshal(j.Params, &p); err != nil || p.SetID == "" {
		return nil, errors.New("conf_backup params: set_id is required")
	}
	var res api.ConfBackupResult
	prog("copy the conf files", 0)
	cs, err := h.w.Snapshots(ctx, nil, api.ConfManual, p.SetID)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		res.Copies = append(res.Copies, api.ConfigEntry{Key: c.Ref.Key, SHA256: c.Ref.SHA256, Kind: api.ConfManual, SetID: p.SetID,
			Change: api.ConfigCopied, JobID: j.ID, DetectedAt: time.Now().UTC(), Package: c.File.Package, Path: c.File.Path})
		if res.Copies[len(res.Copies)-1].Package == "" {
			res.Copies[len(res.Copies)-1].Package = c.File.Engine
		}
	}
	if len(res.Copies) == 0 && p.Change == "" {
		return nil, errors.New("no configuration file to copy on this host (no package with conf files installed)")
	}
	if res.Copies == nil {
		res.Copies = []api.ConfigEntry{} // a change's step on a server with nothing installed yet
	}
	return json.Marshal(res)
}

func (confBackupJob) Precheck(context.Context, api.Job, jobrunner.Progress) error  { return nil }
func (confBackupJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// confStores opens where the policy keeps the copies, local first (docs/conf-backup-redesign.md
// 8): the agent's bucket or the named storage the controller resolved, the local directory, or
// both.
func confStores(o *bstore.Opener) func(context.Context, api.ConfPolicy) ([]configwatch.Store, error) {
	return func(ctx context.Context, p api.ConfPolicy) ([]configwatch.Store, error) {
		var out []configwatch.Store
		if p.LocationOf() != api.LocationS3 {
			st, err := o.Local(p.LocalPathOf())
			if err != nil {
				return nil, err
			}
			out = append(out, configwatch.Store{S: st, Location: api.LocationLocal, Dir: st.Dir()})
		}
		if p.LocationOf() != api.LocationLocal {
			st, err := o.S3(ctx, p.Resolved)
			if err != nil {
				return nil, err
			}
			name := ""
			if p.Resolved != nil && p.Resolved.Name != api.DefaultStorage {
				name = p.Resolved.Name
			}
			out = append(out, configwatch.Store{S: st, Location: api.LocationS3, Storage: name})
		}
		return out, nil
	}
}

// confDeleteJob deletes local copies the controller no longer keeps (docs/conf-backup-redesign.md
// 9): past local_keep, or of a deleted manual file backup. Only copies of this host under a
// history prefix are deleted, never the copy that describes a file now.
type confDeleteJob struct {
	w      *configwatch.Watcher
	stores *bstore.Opener
	env    api.Env
	host   string
}

func (h confDeleteJob) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	var p api.ConfDeleteParams
	if err := json.Unmarshal(j.Params, &p); err != nil || len(p.Copies) == 0 {
		return nil, errors.New("conf_delete params: copies are required")
	}
	own := fmt.Sprintf("backups/%s/%s/", h.env, h.host)
	for _, c := range p.Copies {
		if !strings.HasPrefix(c.Key, own) || !strings.Contains(c.Key, "/history/") || !strings.HasSuffix(c.Key, ".json") || strings.Contains(c.Key, "..") {
			return nil, fmt.Errorf("refusing to delete %q: not a file copy of %s", c.Key, h.host)
		}
	}
	res := api.ConfDeleteResult{Deleted: []string{}}
	prog("delete the local copies", 0)
	for i, c := range p.Copies {
		if h.w != nil && h.w.InUse(c.Key) {
			continue // the controller has not heard of a newer copy yet
		}
		st, err := h.stores.Local(c.Dir)
		if err != nil {
			return nil, err
		}
		if err := st.Delete(ctx, []string{c.Key}); err != nil && !errors.Is(err, s3store.ErrNotFound) {
			return nil, fmt.Errorf("%s: %w", c.Key, err)
		}
		res.Deleted = append(res.Deleted, c.Key)
		prog("delete the local copies", float64(i+1)/float64(len(p.Copies)))
	}
	return json.Marshal(res)
}

func (confDeleteJob) Precheck(context.Context, api.Job, jobrunner.Progress) error  { return nil }
func (confDeleteJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
