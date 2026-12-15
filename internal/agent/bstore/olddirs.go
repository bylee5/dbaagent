package bstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Old data directories (docs/backup-redesign.md 10): a full restore renames the data and binlog
// directories to <dir>.before-restore-<time> and deletes nothing. The inventory reports them
// and restore_cleanup deletes the ones an operator picks.

var oldDirRE = regexp.MustCompile(`\.before-restore-(\d{8}T\d{6}Z)$`)

// OldDirs finds the directories restores moved aside next to the instances' data directories.
type OldDirs struct {
	mu    sync.Mutex
	sizes map[string]int64 // moved-aside directories do not change: sized once
}

// Find lists them, oldest first.
func (o *OldDirs) Find(instances []api.Instance) []api.OldDir {
	var out []api.OldDir
	seen := map[string]bool{}
	for _, in := range instances {
		if in.Datadir == "" || !filepath.IsAbs(in.Datadir) {
			continue
		}
		parent := filepath.Dir(filepath.Clean(in.Datadir))
		matches, _ := filepath.Glob(filepath.Join(parent, "*.before-restore-*"))
		for _, p := range matches {
			mt := oldDirRE.FindStringSubmatch(p)
			if mt == nil || seen[p] {
				continue
			}
			if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
				continue
			}
			seen[p] = true
			at, _ := time.Parse("20060102T150405Z", mt[1])
			out = append(out, api.OldDir{Engine: in.Engine, Path: p, Bytes: o.size(p), MovedAt: at})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MovedAt.Before(out[j].MovedAt) })
	return out
}

func (o *OldDirs) size(p string) int64 {
	o.mu.Lock()
	if n, ok := o.sizes[p]; ok {
		o.mu.Unlock()
		return n
	}
	o.mu.Unlock()
	var n int64
	_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	o.mu.Lock()
	if o.sizes == nil {
		o.sizes = map[string]int64{}
	}
	o.sizes[p] = n
	o.mu.Unlock()
	return n
}

// Cleanup is restore_cleanup: it deletes directories Find lists, nothing else.
type Cleanup struct {
	Dirs *OldDirs
	// Instances are the database servers on the host now.
	Instances func(ctx context.Context) []api.Instance
}

func (h Cleanup) plan(ctx context.Context, j api.Job) ([]api.OldDir, error) {
	var p api.RestoreCleanupParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	if len(p.Paths) == 0 {
		return nil, errors.New("params.paths is empty")
	}
	found := map[string]api.OldDir{}
	for _, d := range h.Dirs.Find(h.Instances(ctx)) {
		found[d.Path] = d
	}
	var out []api.OldDir
	for _, path := range p.Paths {
		d, ok := found[filepath.Clean(path)]
		if !ok {
			return nil, fmt.Errorf("%s is not a directory a restore moved aside next to a data directory", path)
		}
		out = append(out, d)
	}
	return out, nil
}

func (h Cleanup) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := h.plan(ctx, j)
	return err
}

func (h Cleanup) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	dirs, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	var res api.RestoreCleanupResult
	for i, d := range dirs {
		prog(fmt.Sprintf("deleting %s (%d/%d)", d.Path, i+1, len(dirs)), float64(i)/float64(len(dirs)))
		if err := os.RemoveAll(d.Path); err != nil {
			return nil, err
		}
		res.Deleted = append(res.Deleted, d.Path)
		res.Bytes += d.Bytes
		h.Dirs.mu.Lock()
		delete(h.Dirs.sizes, d.Path)
		h.Dirs.mu.Unlock()
	}
	return json.Marshal(res)
}

func (h Cleanup) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
