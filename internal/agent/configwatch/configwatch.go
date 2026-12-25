// Package configwatch keeps the conf backups of a server's configuration files (DESIGN 8.2,
// docs/conf-backup-redesign.md): while the server's conf policy is on, every few minutes it
// compares each file of the installed packages (and the policy's extra paths), with its secrets
// masked, to the last copy; a change is copied (<prefix>history/) to where the policy keeps the
// copies (the bucket, a named S3 storage, a local directory or local and S3, section 8) and
// reported to the controller through the outbox. Once a day current.json is rewritten so the bucket shows the
// file is still watched and its lifecycle rule never removes the only copy. Snapshot copies files
// on request (a manual conf backup, or a backup taken while the policy is off) without touching
// that history.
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
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// maxSize bounds a watched file: a configuration file is a few KiB.
const maxSize = catalog.ConfMaxSize

// File is one watched file.
type File struct {
	// Engine marks an engine's server file (my.cnf, mongod.conf): kept under the bucket path the
	// config history always used, its check times exported as dba_config_* metrics.
	Engine  string
	Path    string
	Managed func() bool // the agent manages the engine on this host (engine files)
	Package string      // "" means Engine
	Format  string      // "" means the engine's
	Secrets []string    // nil means the engine's ("password")
	// Read makes a virtual file: its content comes from Read, not from Path (SQL Server keeps
	// its settings in the server, docs/windows-mssql.md 5.4). It is never restored.
	Read func(context.Context) ([]byte, error)
}

func (f File) pkg() string {
	if f.Package == "" {
		return f.Engine
	}
	return f.Package
}

func (f File) format() string {
	if f.Format == "" {
		return configfile.EngineFormat(f.Engine)
	}
	return f.Format
}

func (f File) secrets() []string {
	if f.Secrets == nil {
		return []string{"password"}
	}
	return f.Secrets
}

// Watcher checks the files.
type Watcher struct {
	// Files are always considered (the engines' files, while Managed).
	Files []File
	// Targets lists the other files to watch now: the installed packages' and the policy's extra
	// paths, globs expanded (nil: none).
	Targets func(ctx context.Context) []File
	// Stores opens where the copies go under the policy, local first (docs/conf-backup-redesign.md
	// 8); nil means the bucket only.
	Stores    func(ctx context.Context, p api.ConfPolicy) ([]Store, error)
	Bucket    func(ctx context.Context) (*s3store.Store, error)
	Env       api.Env
	Host      string
	StateFile string                 // /var/lib/dba-agent/config-watch.json
	Report    func(api.ConfigChange) // to the controller (outbox)
	Checked   func(engine string, at time.Time)
	Changed   func(engine string, at time.Time)
	Every     time.Duration // overrides the policy's interval when set (labs, tests); else 5m without a Policy
	Daily     time.Duration // current.json; default 24h
	// Policy is the server's conf policy; nil means on, every Every (tests).
	Policy func() api.ConfPolicy
	// Off is told an engine is not watched (policy off), so its check time is not exported and
	// the stale alert stays quiet.
	Off func(engine string)
	Now func() time.Time
	Log *slog.Logger

	mu    sync.Mutex // one check at a time
	state map[string]*fileState
	jobs  map[string]string // package -> the job holding it
	last  string            // the last key written, so two copies in one second differ
}

// fileState is what the last check saw, kept across restarts. It is keyed by path ("backup:"
// + path for the last copy taken with a backup); agents before conf backup step 2 keyed it by
// engine, which load moves to the engine file's path.
type fileState struct {
	Exists  bool      `json:"exists"`
	SHA256  string    `json:"sha256"`
	Key     string    `json:"key"` // history key of the last copy
	Current time.Time `json:"current"`
	Changed time.Time `json:"changed"`
	Checked time.Time `json:"checked"`
	Package string    `json:"package,omitempty"`
	Format  string    `json:"format,omitempty"`
	Engine  string    `json:"engine,omitempty"`
}

// Store is a place copies are written to: S3 (the agent's bucket or a named storage) or a
// local directory.
type Store struct {
	S        *s3store.Store
	Location string // api.LocationS3 or api.LocationLocal
	Storage  string // the named S3 storage; "" the agent's bucket
	Dir      string // the local directory
}

// where sums up stores for a report: s3, local or both, the S3 storage and the local directory.
func where(sts []Store) (location, storage, dir string) {
	s3, local := false, false
	for _, st := range sts {
		if st.Location == api.LocationLocal {
			local, dir = true, st.Dir
		} else {
			s3, storage = true, st.Storage
		}
	}
	switch {
	case s3 && local:
		return api.LocationBoth, storage, dir
	case local:
		return api.LocationLocal, "", dir
	}
	return api.LocationS3, storage, ""
}

// Ref is the copy that describes a file now.
type Ref struct {
	SHA256 string
	Key    string
}

// Copied is a file copied by Snapshots.
type Copied struct {
	File File
	Ref  Ref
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
		for _, pfx := range []string{"", "backup:"} {
			if st := w.state[pfx+f.Engine]; st != nil && w.state[pfx+f.Path] == nil {
				st.Package, st.Format, st.Engine = f.pkg(), f.format(), f.Engine
				w.state[pfx+f.Path] = st
				delete(w.state, pfx+f.Engine)
			}
		}
		if st := w.state[f.Path]; st != nil {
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
	if engine == "" {
		return
	}
	if w.Checked != nil && !st.Checked.IsZero() {
		w.Checked(engine, st.Checked)
	}
	if w.Changed != nil && !st.Changed.IsZero() {
		w.Changed(engine, st.Changed)
	}
}

func (w *Watcher) policy() api.ConfPolicy {
	if w.Policy == nil {
		return api.ConfPolicy{}
	}
	return w.Policy()
}

// stores opens where the copies go now.
func (w *Watcher) stores(ctx context.Context) ([]Store, error) {
	if w.Stores != nil {
		sts, err := w.Stores(ctx, w.policy())
		if err == nil && len(sts) == 0 {
			err = errors.New("no place for the file copies")
		}
		return sts, err
	}
	if w.Bucket == nil {
		return nil, errors.New("no backup bucket in agent.yaml (backup.bucket)")
	}
	b, err := w.Bucket(ctx)
	if err != nil {
		return nil, err
	}
	return []Store{{S: b, Location: api.LocationS3}}, nil
}

// report fills in where the copy went and sends ch; a copy with no S3 copy goes along.
func (w *Watcher) report(ch api.ConfigChange, sts []Store, snap api.ConfigSnapshot) {
	if w.Report == nil {
		return
	}
	ch.Location, ch.Storage, ch.LocalPath = where(sts)
	ch.Bytes = int64(len(encode(snap)))
	if ch.Location == api.LocationLocal {
		ch.Copy = &snap
	}
	w.Report(ch)
}

// putAll writes the copy to every store.
func putAll(ctx context.Context, sts []Store, key string, s api.ConfigSnapshot) error {
	for _, st := range sts {
		if err := put(ctx, st.S, key, s); err != nil {
			return fmt.Errorf("%s: %w", st.Location, err)
		}
	}
	return nil
}

// readAny reads a copy from the first store that has it (s3store.ErrNotFound when none does).
func (w *Watcher) readAny(ctx context.Context, sts []Store, key string) (api.ConfigSnapshot, error) {
	err := s3store.ErrNotFound
	for _, st := range sts {
		var s api.ConfigSnapshot
		if s, err = w.read(ctx, st.S, key); err == nil {
			return s, nil
		}
		if !errors.Is(err, s3store.ErrNotFound) {
			return s, err
		}
	}
	return api.ConfigSnapshot{}, err
}

// InUse says whether key is the copy that describes a file now (it must not be deleted).
func (w *Watcher) InUse(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.load()
	for _, st := range w.state {
		if st.Key == key {
			return true
		}
	}
	return false
}

// Enabled says whether the server's conf policy is on.
func (w *Watcher) Enabled() bool { return w.Policy == nil || w.Policy().Enabled }

func (w *Watcher) every() time.Duration {
	switch {
	case w.Every > 0:
		return w.Every
	case w.Policy != nil:
		return w.Policy().Interval()
	}
	return 5 * time.Minute
}

// watched lists the files to consider now: the managed engine files and the targets, minus the
// packages and files the policy turns off.
func (w *Watcher) watched(ctx context.Context) []File {
	var pol api.ConfPolicy
	if w.Policy != nil {
		pol = w.Policy()
	}
	var out []File
	for _, f := range w.candidates(ctx) {
		if !slices.Contains(pol.Off, f.pkg()) && !pol.FileOff(f.Path) {
			out = append(out, f)
		}
	}
	return out
}

// candidates are the files that can be watched, whatever the policy turns off.
func (w *Watcher) candidates(ctx context.Context) []File {
	var out []File
	seen := map[string]bool{}
	add := func(f File) {
		if !seen[f.Path] {
			seen[f.Path] = true
			out = append(out, f)
		}
	}
	for _, f := range w.Files {
		if f.Managed == nil || f.Managed() {
			add(f)
		}
	}
	if w.Targets != nil {
		for _, f := range w.Targets(ctx) {
			add(f)
		}
	}
	return out
}

// Candidates lists the files this host can file-back up, for the inventory (the policy's
// per-file rules are set on them, docs/conf-backup-redesign.md 5.5).
func (w *Watcher) Candidates(ctx context.Context) []api.ConfTarget {
	var out []api.ConfTarget
	for _, f := range w.candidates(ctx) {
		t := api.ConfTarget{Package: f.pkg(), Path: f.Path, Engine: f.Engine, Format: f.format()}
		if _, err := os.Stat(f.Path); f.Read == nil && errors.Is(err, fs.ErrNotExist) {
			t.Missing = true
		}
		out = append(out, t)
	}
	return out
}

// Run checks every interval of the policy while it is on, until ctx ends. A policy change
// applies at the next minute at the latest.
func (w *Watcher) Run(ctx context.Context) {
	w.mu.Lock()
	w.load()
	w.mu.Unlock()
	var last time.Time
	for {
		if !w.Enabled() {
			for _, e := range []string{api.EngineMySQL, api.EngineMongoDB, api.EnginePostgreSQL} {
				if w.Off != nil {
					w.Off(e)
				}
			}
			last = time.Time{}
		} else if last.IsZero() || w.now().Sub(last) >= w.every() {
			last = w.now()
			w.CheckAll(ctx)
		}
		wait := min(w.every(), time.Minute)
		if !last.IsZero() {
			wait = min(wait, max(time.Second, w.every()-w.now().Sub(last)))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// CheckAll compares every watched file, and reports the files it watched before that are gone
// (their package removed) as deleted.
func (w *Watcher) CheckAll(ctx context.Context) {
	files := w.watched(ctx)
	for _, f := range files {
		if err := w.checkLocked(ctx, f); err != nil && ctx.Err() == nil {
			w.Log.Warn("config check", "package", f.pkg(), "path", f.Path, "err", err)
		}
	}
	w.mu.Lock()
	var gone []File
	seen := map[string]bool{}
	for _, f := range files {
		seen[f.Path] = true
	}
	for path, st := range w.state {
		if filepath.IsAbs(path) && st.Exists && !seen[path] {
			if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
				gone = append(gone, File{Engine: st.Engine, Path: path, Package: st.Package, Format: st.Format, Secrets: []string{}})
			}
		}
	}
	w.mu.Unlock()
	sort.Slice(gone, func(i, j int) bool { return gone[i].Path < gone[j].Path })
	for _, f := range gone {
		if err := w.checkLocked(ctx, f); err != nil && ctx.Err() == nil {
			w.Log.Warn("config check", "package", f.pkg(), "path", f.Path, "err", err)
		}
	}
}

func (w *Watcher) checkLocked(ctx context.Context, f File) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.load()
	_, err := w.check(ctx, f)
	return err
}

// Hold marks jobID as holding pkg: a change found until release is the job's. release checks
// once more, so a change the job made is attributed to it even when it ends between two regular
// checks.
func (w *Watcher) Hold(ctx context.Context, pkg, jobID string) (release func()) {
	return w.HoldPackages(ctx, []string{pkg}, jobID)
}

// HoldPackages is Hold for several packages (an engine and its exporter, say).
func (w *Watcher) HoldPackages(ctx context.Context, pkgs []string, jobID string) (release func()) {
	w.mu.Lock()
	if w.jobs == nil {
		w.jobs = map[string]string{}
	}
	for _, p := range pkgs {
		w.jobs[p] = jobID
	}
	w.mu.Unlock()
	return func() {
		if w.Enabled() { // policy off: no history to attribute the change in
			ctx := context.WithoutCancel(ctx)
			held := map[string]bool{}
			for _, p := range pkgs {
				held[p] = true
			}
			for _, f := range w.watched(ctx) {
				if held[f.pkg()] {
					if err := w.checkLocked(ctx, f); err != nil {
						w.Log.Warn("config check after job", "package", f.pkg(), "path", f.Path, "job", jobID, "err", err)
					}
				}
			}
		}
		w.mu.Lock()
		for _, p := range pkgs {
			if w.jobs[p] == jobID {
				delete(w.jobs, p)
			}
		}
		w.mu.Unlock()
	}
}

// Check compares engine's file now and returns the copy that describes it ("" when the file is
// not watched on this host: engine not managed).
func (w *Watcher) Check(ctx context.Context, engine string) (Ref, error) {
	f, ok := w.file(engine)
	if !ok {
		return Ref{}, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.load()
	return w.check(ctx, f)
}

// Refs checks the watched files of the packages now and returns their copies (a DB backup's conf
// set, docs/conf-backup-redesign.md 4.3).
func (w *Watcher) Refs(ctx context.Context, pkgs []string) []api.ConfRef {
	want := map[string]bool{}
	for _, p := range pkgs {
		want[p] = true
	}
	var out []api.ConfRef
	for _, f := range w.watched(ctx) {
		if !want[f.pkg()] {
			continue
		}
		w.mu.Lock()
		w.load()
		r, err := w.check(ctx, f)
		w.mu.Unlock()
		if err != nil {
			w.Log.Warn("config check for the backup manifest", "package", f.pkg(), "path", f.Path, "err", err)
			continue
		}
		if r.Key != "" {
			out = append(out, api.ConfRef{Package: f.pkg(), Path: f.Path, Key: r.Key, SHA256: r.SHA256})
		}
	}
	return out
}

// read the file as a masked copy; exists is false when there is no such file.
func readFile(f File) (snap api.ConfigSnapshot, exists bool, err error) {
	if f.Read != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		raw, err := f.Read(ctx)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return snap, false, nil
		case err != nil:
			return snap, false, err
		case len(raw) > maxSize:
			return snap, false, fmt.Errorf("%s is over %d bytes", f.Path, maxSize)
		}
		snap.Content = configfile.RedactAs(f.format(), f.secrets(), string(raw))
		snap.SHA256 = configfile.SHA256(snap.Content)
		snap.Size, snap.Mode = int64(len(raw)), "virtual"
		return snap, true, nil
	}
	fi, err := os.Lstat(f.Path)
	if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if f.Engine == "" {
			return snap, false, fmt.Errorf("%s is a symlink: only regular files are copied", f.Path)
		}
		fi, err = os.Stat(f.Path) // an engine's file at its configured path may be a link
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return snap, false, nil
	case err != nil:
		return snap, false, err
	case !fi.Mode().IsRegular() || fi.Size() > maxSize:
		return snap, false, fmt.Errorf("%s is not a regular file of at most %d bytes", f.Path, maxSize)
	}
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return snap, false, err
	}
	snap.Content = configfile.RedactAs(f.format(), f.secrets(), string(raw))
	snap.SHA256 = configfile.SHA256(snap.Content)
	snap.Size, snap.Mode, snap.MTime = fi.Size(), fmt.Sprintf("%04o", fi.Mode().Perm()), fi.ModTime().UTC()
	return snap, true, nil
}

func (w *Watcher) snapshotOf(f File, now time.Time) api.ConfigSnapshot {
	s := api.ConfigSnapshot{Engine: f.Engine, Path: f.Path, DetectedAt: now, CheckedAt: now, JobID: w.jobs[f.pkg()]}
	if f.Engine == "" { // engine copies keep their old form
		s.Package, s.Format = f.pkg(), f.format()
	}
	return s
}

func (w *Watcher) prefix(f File) string {
	return configfile.FilePrefix(string(w.Env), w.Host, f.pkg(), f.Path, f.Engine)
}

func (w *Watcher) check(ctx context.Context, f File) (Ref, error) {
	now := w.now()
	prev := w.state[f.Path]
	snap := w.snapshotOf(f, now)
	read, exists, err := readFile(f)
	switch {
	case err != nil:
		return Ref{}, err
	case !exists:
		if prev == nil || !prev.Exists {
			return Ref{}, nil // never there, or already reported deleted
		}
		snap.Change = api.ConfigDeleted
	default:
		snap.Content, snap.SHA256, snap.Size, snap.Mode, snap.MTime = read.Content, read.SHA256, read.Size, read.Mode, read.MTime
		switch {
		case prev == nil:
			snap.Change = api.ConfigInitial
		case !prev.Exists:
			snap.Change = api.ConfigCreated
		case prev.SHA256 != snap.SHA256:
			snap.Change = api.ConfigModified
		}
	}

	sts, err := w.stores(ctx)
	if err != nil {
		return Ref{}, err
	}
	prefix := w.prefix(f)
	daily := w.Daily
	if daily <= 0 {
		daily = 24 * time.Hour
	}
	if snap.Change == "" { // unchanged
		snap.Key = prev.Key
		if now.Sub(prev.Current) >= daily {
			// the copy of the last change, with today's check time
			old, err := w.readAny(ctx, sts, prev.Key)
			if errors.Is(err, s3store.ErrNotFound) {
				// the copy is gone (or the policy moved the copies elsewhere): start the history again
				delete(w.state, f.Path)
				return w.check(ctx, f)
			}
			if err != nil {
				return Ref{}, err
			}
			old.CheckedAt = now
			if err := putAll(ctx, sts, configfile.CurrentKey(prefix), old); err != nil {
				return Ref{}, err
			}
			prev.Current = now
		}
		prev.Checked = now
		w.metrics(f.Engine, prev)
		return Ref{SHA256: prev.SHA256, Key: prev.Key}, w.save()
	}

	snap.Key = configfile.HistoryKey(prefix, now, snap.SHA256)
	for t := now; w.taken(snap.Key); {
		t = t.Add(time.Second)
		snap.Key = configfile.HistoryKey(prefix, t, snap.SHA256)
	}
	if err := putAll(ctx, sts, snap.Key, snap); err != nil {
		return Ref{}, err
	}
	w.last = snap.Key
	if err := putAll(ctx, sts, configfile.CurrentKey(prefix), snap); err != nil {
		return Ref{}, err
	}
	ch := api.ConfigChange{Engine: f.Engine, Path: f.Path, Package: f.pkg(), Format: f.format(), Change: snap.Change, NewKey: snap.Key,
		SHA256: snap.SHA256, JobID: snap.JobID, DetectedAt: now}
	if prev != nil {
		ch.OldKey = prev.Key
	}
	w.report(ch, sts, snap)
	st := &fileState{Exists: snap.Change != api.ConfigDeleted, SHA256: snap.SHA256, Key: snap.Key,
		Current: now, Changed: now, Checked: now, Package: f.pkg(), Format: f.format(), Engine: f.Engine}
	w.state[f.Path] = st
	w.metrics(f.Engine, st)
	w.Log.Info("config file "+snap.Change, "engine", f.Engine, "package", f.pkg(), "path", f.Path, "key", snap.Key, "job", snap.JobID)
	return Ref{SHA256: st.SHA256, Key: st.Key}, w.save()
}

// file is the watched file of engine, if the agent manages the engine here.
func (w *Watcher) file(engine string) (File, bool) {
	for _, f := range w.Files {
		if f.Engine == engine {
			return f, f.Managed == nil || f.Managed()
		}
	}
	return File{}, false
}

// Watched lists the files watched on this host now.
func (w *Watcher) Watched(ctx context.Context) []File { return w.watched(ctx) }

// Snapshot copies engine's file now as kind (api.ConfManual with the manual conf backup setID,
// or api.ConfBackup for a backup on a server whose policy is off) and reports the copy. It does
// not change the automatic history. A backup copy whose content is that of the previous backup
// copy is reused. ok is false when the engine is not managed here or its file does not exist.
func (w *Watcher) Snapshot(ctx context.Context, engine, kind, setID string) (ref Ref, ok bool, err error) {
	f, managed := w.file(engine)
	if !managed {
		return Ref{}, false, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.load()
	return w.snapshot(ctx, f, kind, setID)
}

// Snapshots copies the watched files keep selects (all when nil) as Snapshot does.
func (w *Watcher) Snapshots(ctx context.Context, keep func(File) bool, kind, setID string) ([]Copied, error) {
	var out []Copied
	for _, f := range w.watched(ctx) {
		if keep != nil && !keep(f) {
			continue
		}
		w.mu.Lock()
		w.load()
		r, ok, err := w.snapshot(ctx, f, kind, setID)
		w.mu.Unlock()
		if err != nil {
			return out, fmt.Errorf("%s: %w", f.Path, err)
		}
		if ok {
			out = append(out, Copied{File: f, Ref: r})
		}
	}
	return out, nil
}

func (w *Watcher) snapshot(ctx context.Context, f File, kind, setID string) (Ref, bool, error) {
	read, exists, err := readFile(f)
	if err != nil || !exists {
		return Ref{}, false, err
	}
	now := w.now()
	snap := w.snapshotOf(f, now)
	snap.Change, snap.Kind, snap.SetID = api.ConfigCopied, kind, setID
	snap.Content, snap.SHA256, snap.Size, snap.Mode, snap.MTime = read.Content, read.SHA256, read.Size, read.Mode, read.MTime
	bkey := "backup:" + f.Path
	if prev := w.state[bkey]; kind == api.ConfBackup && prev != nil && prev.SHA256 == snap.SHA256 {
		return Ref{SHA256: prev.SHA256, Key: prev.Key}, true, nil
	}
	sts, err := w.stores(ctx)
	if err != nil {
		return Ref{}, false, err
	}
	prefix := w.prefix(f)
	snap.Key = configfile.HistoryKey(prefix, now, snap.SHA256)
	for t := now; w.taken(snap.Key); { // never overwrite another copy written this second
		t = t.Add(time.Second)
		snap.Key = configfile.HistoryKey(prefix, t, snap.SHA256)
	}
	if err := putAll(ctx, sts, snap.Key, snap); err != nil {
		return Ref{}, false, err
	}
	w.last = snap.Key
	w.report(api.ConfigChange{Engine: f.Engine, Path: f.Path, Package: f.pkg(), Format: f.format(), Change: api.ConfigCopied,
		NewKey: snap.Key, SHA256: snap.SHA256, JobID: snap.JobID, DetectedAt: now, Kind: kind, SetID: setID}, sts, snap)
	if kind == api.ConfBackup {
		w.state[bkey] = &fileState{Exists: true, SHA256: snap.SHA256, Key: snap.Key, Changed: now, Checked: now,
			Package: f.pkg(), Format: f.format(), Engine: f.Engine}
		if err := w.save(); err != nil {
			return Ref{}, false, err
		}
	}
	w.Log.Info("config file copied", "engine", f.Engine, "package", f.pkg(), "path", f.Path, "kind", kind, "set", setID, "key", snap.Key)
	return Ref{SHA256: snap.SHA256, Key: snap.Key}, true, nil
}

// taken says whether key is a copy this watcher knows of.
func (w *Watcher) taken(key string) bool {
	if key == w.last {
		return true
	}
	for _, st := range w.state {
		if st.Key == key {
			return true
		}
	}
	return false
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
	return b.Put(ctx, key, bytes.NewReader(encode(s)))
}

// encode is a copy as it is written.
func encode(s api.ConfigSnapshot) []byte {
	raw, _ := json.MarshalIndent(s, "", "  ")
	return raw
}

// DefaultStateFile is the state file in the agent's state directory.
func DefaultStateFile(stateDir string) string { return filepath.Join(stateDir, "config-watch.json") }

// Candidate is the file at path that the agent can copy (engine: an engine's file when path is
// "", for older copies), whatever the policy turns off: a conf restore writes only such a file.
func (w *Watcher) Candidate(ctx context.Context, path, engine string) (File, bool) {
	for _, f := range w.candidates(ctx) {
		if (path != "" && f.Path == path) || (path == "" && engine != "" && f.Engine == engine) {
			return f, true
		}
	}
	return File{}, false
}

// SnapshotFile copies one file now (a manual copy into setID), whatever the policy turns off.
// ok is false when the file does not exist.
func (w *Watcher) SnapshotFile(ctx context.Context, f File, kind, setID string) (Ref, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.load()
	return w.snapshot(ctx, f, kind, setID)
}

// FileFormat is the file's format (ini, yaml, env, text).
func (f File) FileFormat() string { return f.format() }

// MaskKeys are the key fragments whose values the copies mask.
func (f File) MaskKeys() []string { return f.secrets() }

// PackageName is the file's package (an engine's name for its server file).
func (f File) PackageName() string { return f.pkg() }
