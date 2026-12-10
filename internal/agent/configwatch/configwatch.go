// Package configwatch keeps the history of the engines' configuration files (DESIGN 8.2):
// every few minutes it compares my.cnf and mongod.conf, with their secrets masked, to the last
// copy; a change is copied to the bucket (config/<file>/history/) and reported to the
// controller through the outbox. Once a day current.json is rewritten so the bucket shows the
// file is still watched and its lifecycle rule never removes the only copy.
package configwatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// maxSize bounds a watched file: a configuration file is a few KiB.
const maxSize = 1 << 20

// File is one watched file.
type File struct {
	Engine  string
	Path    string
	Managed func() bool // the agent manages the engine on this host
}

// Watcher checks the files.
type Watcher struct {
	Files     []File
	Bucket    func(ctx context.Context) (*s3store.Store, error)
	Env       api.Env
	Host      string
	StateFile string                 // /var/lib/dba-agent/config-watch.json
	Report    func(api.ConfigChange) // to the controller (outbox)
	Checked   func(engine string, at time.Time)
	Changed   func(engine string, at time.Time)
	Every     time.Duration // default 5m
	Daily     time.Duration // current.json; default 24h
	Now       func() time.Time
	Log       *slog.Logger

	mu    sync.Mutex // one check at a time
	state map[string]*fileState
	jobs  map[string]string // engine -> the job holding the instance
}

// fileState is what the last check saw, kept across restarts.
type fileState struct {
	Exists  bool      `json:"exists"`
	SHA256  string    `json:"sha256"`
	Key     string    `json:"key"` // history key of the last copy
	Current time.Time `json:"current"`
	Changed time.Time `json:"changed"`
	Checked time.Time `json:"checked"`
}

// Ref is the copy that describes a file now.
type Ref struct {
	SHA256 string
	Key    string
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

func (w *Watcher) load() {
	if w.state != nil {
		return
	}
	w.state = map[string]*fileState{}
	if raw, err := os.ReadFile(w.StateFile); err == nil {
		if err := json.Unmarshal(raw, &w.state); err != nil {
			w.Log.Warn("config watch state unreadable; starting over", "file", w.StateFile, "err", err)
			w.state = map[string]*fileState{}
		}
	}
	for _, f := range w.Files {
		if st := w.state[f.Engine]; st != nil {
			w.metrics(f.Engine, st)
		}
	}
}

func (w *Watcher) save() error {
	raw, _ := json.MarshalIndent(w.state, "", "  ")
	tmp := w.StateFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, w.StateFile)
}

func (w *Watcher) metrics(engine string, st *fileState) {
	if w.Checked != nil && !st.Checked.IsZero() {
		w.Checked(engine, st.Checked)
	}
	if w.Changed != nil && !st.Changed.IsZero() {
		w.Changed(engine, st.Changed)
	}
}

// Run checks every Every until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	every := w.Every
	if every <= 0 {
		every = 5 * time.Minute
	}
	w.mu.Lock()
	w.load()
	w.mu.Unlock()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for _, f := range w.Files {
			if _, err := w.Check(ctx, f.Engine); err != nil && ctx.Err() == nil {
				w.Log.Warn("config check", "engine", f.Engine, "path", f.Path, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Hold marks jobID as holding engine's instance: a change found until release is the job's.
// release checks once more, so a change the job made is attributed to it even when it ends
// between two regular checks.
func (w *Watcher) Hold(ctx context.Context, engine, jobID string) (release func()) {
	w.mu.Lock()
	if w.jobs == nil {
		w.jobs = map[string]string{}
	}
	w.jobs[engine] = jobID
	w.mu.Unlock()
	return func() {
		if _, err := w.Check(context.WithoutCancel(ctx), engine); err != nil {
			w.Log.Warn("config check after job", "engine", engine, "job", jobID, "err", err)
		}
		w.mu.Lock()
		if w.jobs[engine] == jobID {
			delete(w.jobs, engine)
		}
		w.mu.Unlock()
	}
}

// Check compares engine's file now and returns the copy that describes it ("" when the file is
// not watched on this host: engine not managed).
func (w *Watcher) Check(ctx context.Context, engine string) (Ref, error) {
	var f *File
	for i := range w.Files {
		if w.Files[i].Engine == engine {
			f = &w.Files[i]
		}
	}
	if f == nil || (f.Managed != nil && !f.Managed()) {
		return Ref{}, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.load()
	return w.check(ctx, *f)
}

func (w *Watcher) check(ctx context.Context, f File) (Ref, error) {
	now := w.now()
	prev := w.state[f.Engine]
	snap := api.ConfigSnapshot{Engine: f.Engine, Path: f.Path, DetectedAt: now, CheckedAt: now, JobID: w.jobs[f.Engine]}
	fi, err := os.Stat(f.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if prev == nil || !prev.Exists {
			return Ref{}, nil // never there, or already reported deleted
		}
		snap.Change = api.ConfigDeleted
	case err != nil:
		return Ref{}, err
	case !fi.Mode().IsRegular() || fi.Size() > maxSize:
		return Ref{}, fmt.Errorf("%s is not a regular file of at most %d bytes", f.Path, maxSize)
	default:
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			return Ref{}, err
		}
		snap.Content = configfile.Redact(f.Engine, string(raw))
		snap.SHA256 = configfile.SHA256(snap.Content)
		snap.Size, snap.Mode, snap.MTime = fi.Size(), fmt.Sprintf("%04o", fi.Mode().Perm()), fi.ModTime().UTC()
		switch {
		case prev == nil:
			snap.Change = api.ConfigInitial
		case !prev.Exists:
			snap.Change = api.ConfigCreated
		case prev.SHA256 != snap.SHA256:
			snap.Change = api.ConfigModified
		}
	}

	bucket, err := w.Bucket(ctx)
	if err != nil {
		return Ref{}, err
	}
	prefix := configfile.Prefix(string(w.Env), w.Host, f.Engine)
	daily := w.Daily
	if daily <= 0 {
		daily = 24 * time.Hour
	}
	if snap.Change == "" { // unchanged
		snap.Key = prev.Key
		if now.Sub(prev.Current) >= daily {
			// the copy of the last change, with today's check time
			old, err := w.read(ctx, bucket, prev.Key)
			if errors.Is(err, s3store.ErrNotFound) {
				// the copy is gone from the bucket: start the history again
				delete(w.state, f.Engine)
				return w.check(ctx, f)
			}
			if err != nil {
				return Ref{}, err
			}
			old.CheckedAt = now
			if err := put(ctx, bucket, configfile.CurrentKey(prefix), old); err != nil {
				return Ref{}, err
			}
			prev.Current = now
		}
		prev.Checked = now
		w.metrics(f.Engine, prev)
		return Ref{SHA256: prev.SHA256, Key: prev.Key}, w.save()
	}

	snap.Key = configfile.HistoryKey(prefix, now, snap.SHA256)
	if err := put(ctx, bucket, snap.Key, snap); err != nil {
		return Ref{}, err
	}
	if err := put(ctx, bucket, configfile.CurrentKey(prefix), snap); err != nil {
		return Ref{}, err
	}
	ch := api.ConfigChange{Engine: f.Engine, Path: f.Path, Change: snap.Change, NewKey: snap.Key,
		SHA256: snap.SHA256, JobID: snap.JobID, DetectedAt: now}
	if prev != nil {
		ch.OldKey = prev.Key
	}
	if w.Report != nil {
		w.Report(ch)
	}
	st := &fileState{Exists: snap.Change != api.ConfigDeleted, SHA256: snap.SHA256, Key: snap.Key,
		Current: now, Changed: now, Checked: now}
	w.state[f.Engine] = st
	w.metrics(f.Engine, st)
	w.Log.Info("config file "+snap.Change, "engine", f.Engine, "path", f.Path, "key", snap.Key, "job", snap.JobID)
	return Ref{SHA256: st.SHA256, Key: st.Key}, w.save()
}

func (w *Watcher) read(ctx context.Context, b *s3store.Store, key string) (api.ConfigSnapshot, error) {
	var s api.ConfigSnapshot
	raw, err := b.Get(ctx, key)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(raw, &s)
}

func put(ctx context.Context, b *s3store.Store, key string, s api.ConfigSnapshot) error {
	raw, _ := json.MarshalIndent(s, "", "  ")
	return b.Put(ctx, key, bytes.NewReader(raw))
}

// DefaultStateFile is the state file in the agent's state directory.
func DefaultStateFile(stateDir string) string { return filepath.Join(stateDir, "config-watch.json") }
