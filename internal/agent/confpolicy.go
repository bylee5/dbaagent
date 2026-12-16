package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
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
	if h.w == nil {
		return nil, errors.New("no backup bucket in agent.yaml (backup.bucket): conf copies have nowhere to go")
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
	if len(res.Copies) == 0 {
		return nil, errors.New("no configuration file to copy on this host (no package with conf files installed)")
	}
	return json.Marshal(res)
}

func (confBackupJob) Precheck(context.Context, api.Job, jobrunner.Progress) error  { return nil }
func (confBackupJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
