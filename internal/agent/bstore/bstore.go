// Package bstore picks where an agent's backups go and come from (docs/backup-redesign.md 8): the
// agent's bucket, a named S3 storage the controller describes, or a directory on the server.
// It also copies a local backup to S3, deletes local copies and prunes old local backups;
// deleting from S3 stays the controller's (D9).
package bstore

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Opener opens stores and keeps them.
type Opener struct {
	// Default opens the agent's bucket (agent.yaml backup.*); it fails when none is set.
	Default func(ctx context.Context) (*s3store.Store, error)

	mu    sync.Mutex
	named map[string]*s3store.Store
}

// S3 opens a named storage, or the agent's bucket when st is nil.
func (o *Opener) S3(ctx context.Context, st *api.Storage) (*s3store.Store, error) {
	if st == nil || st.Name == "" || st.Name == api.DefaultStorage {
		if o.Default == nil {
			return nil, errors.New("no backup bucket in agent.yaml (backup.bucket)")
		}
		return o.Default(ctx)
	}
	cfg := s3store.Config{Bucket: st.Bucket, Region: st.Region, Endpoint: st.Endpoint, Prefix: st.Prefix, SSE: st.SSE, KMSKey: st.KMSKey}
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("storage %s has no bucket", st.Name)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("storage %s: %w", st.Name, err)
	}
	key, _ := json.Marshal(cfg)
	o.mu.Lock()
	defer o.mu.Unlock()
	if s := o.named[string(key)]; s != nil {
		return s, nil
	}
	s, err := s3store.New(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("storage %s: %w", st.Name, err)
	}
	if o.named == nil {
		o.named = map[string]*s3store.Store{}
	}
	o.named[string(key)] = s
	return s, nil
}

// Local opens a local directory (created when missing).
func (o *Opener) Local(dir string) (*s3store.Store, error) {
	if dir == "" {
		dir = api.DefaultLocalPath
	}
	dir = hostPath(dir)
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" || filepath.Dir(filepath.Clean(dir)) == filepath.Clean(dir) {
		return nil, fmt.Errorf("local backup path %q must be an absolute directory other than /", dir)
	}
	return s3store.NewLocal(dir)
}

// Target is a store a backup is written to, with the copy it makes.
type Target struct {
	Store *s3store.Store
	Copy  api.ManifestCopy
}

func s3Copy(st *s3store.Store, named *api.Storage) api.ManifestCopy {
	c := api.ManifestCopy{Location: api.LocationS3, Bucket: st.Bucket}
	if named != nil && named.Name != api.DefaultStorage {
		c.Storage = named.Name
	}
	return c
}

// Targets are where a backup with these params goes: the primary, written by the tool, and for
// both a mirror the primary is copied to afterwards.
func (o *Opener) Targets(ctx context.Context, p api.BackupParams) (Target, *Target, error) {
	if err := p.CheckLocation(); err != nil {
		return Target{}, nil, err
	}
	var s3t *Target
	if p.LocationOf() != api.LocationLocal {
		st, err := o.S3(ctx, p.Resolved)
		if err != nil {
			return Target{}, nil, err
		}
		s3t = &Target{Store: st, Copy: s3Copy(st, p.Resolved)}
	}
	if p.LocationOf() == api.LocationS3 {
		return *s3t, nil, nil
	}
	local, err := o.Local(p.LocalPathOf())
	if err != nil {
		return Target{}, nil, err
	}
	lt := Target{Store: local, Copy: api.ManifestCopy{Location: api.LocationLocal, Path: local.Dir()}}
	return lt, s3t, nil
}

// Source opens the store a restore reads: local (the host's own backups only), a named
// storage, or the agent's bucket.
func (o *Opener) Source(ctx context.Context, p api.RestoreParams, host string) (*s3store.Store, error) {
	if p.Location == api.LocationLocal {
		if p.SourceHost != "" && p.SourceHost != host {
			return nil, fmt.Errorf("a local backup of %s can only be restored on %s: restore from an S3 copy", p.SourceHost, p.SourceHost)
		}
		return o.Local(p.LocalPath)
	}
	return o.S3(ctx, p.Resolved)
}

// Prefix is where a backup lives in any store (DESIGN 8).
func Prefix(env api.Env, host, engine, id string) string {
	return fmt.Sprintf("backups/%s/%s/%s/full/%s/", env, host, engine, id)
}

// Finish writes the manifest to the primary and, for a mirror, copies the backup there. A
// failed copy leaves the backup in the primary only; the error says why.
func Finish(ctx context.Context, m *api.Manifest, primary Target, mirror *Target) error {
	m.Copies = []api.ManifestCopy{primary.Copy}
	if primary.Copy.Location == api.LocationS3 {
		m.Bucket = primary.Copy.Bucket
	} else if mirror != nil {
		m.Bucket = mirror.Copy.Bucket
	}
	if mirror != nil {
		m.Copies = append(m.Copies, mirror.Copy)
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := primary.Store.PutBytes(ctx, m.Prefix+"manifest.json", b); err != nil {
		m.Copies = nil
		return err
	}
	if mirror == nil {
		return nil
	}
	if _, err := s3store.Copy(ctx, primary.Store, mirror.Store, m.Prefix); err != nil {
		m.Copies = m.Copies[:1]
		if primary.Copy.Location == api.LocationLocal {
			m.Bucket = ""
		}
		return fmt.Errorf("copying to %s: %w", mirror.Copy.Name(), err)
	}
	return nil
}

// localBackup is a backup found in a local store.
type localBackup struct {
	m     api.Manifest
	bytes int64
}

// Manifests reads the manifests of host's engine backups in a store, newest first (backups
// without one are unfinished and skipped).
func Manifests(ctx context.Context, st *s3store.Store, env api.Env, host, engine string) ([]api.Manifest, error) {
	base := fmt.Sprintf("backups/%s/%s/%s/full/", env, host, engine)
	prefixes, err := st.Prefixes(ctx, base)
	if err != nil {
		return nil, err
	}
	var out []api.Manifest
	for _, p := range prefixes {
		raw, err := st.Get(ctx, p+"manifest.json")
		if err != nil {
			continue
		}
		var m api.Manifest
		if json.Unmarshal(raw, &m) != nil || m.Prefix != p {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out, nil
}

// listLocal reads the manifests of host's engine backups in a local store.
func listLocal(ctx context.Context, local *s3store.Store, env api.Env, host, engine string) ([]localBackup, error) {
	ms, err := Manifests(ctx, local, env, host, engine)
	if err != nil {
		return nil, err
	}
	out := make([]localBackup, len(ms))
	for i, m := range ms {
		objs, _ := local.List(ctx, m.Prefix)
		out[i].m = m
		for _, o := range objs {
			out[i].bytes += o.Size
		}
	}
	return out, nil
}

// Pruned are the local backups beyond the newest keep full ones (with their incrementals),
// manual backups excluded: they stay until someone deletes them. With maxBytes, the oldest
// automatic full backups with their incrementals also go while the backups left (manual ones
// counted) take more than maxBytes; the newest full one and its incrementals always stay.
// over says the backups left still take more than maxBytes.
func pruned(all []localBackup, keep int, maxBytes int64) (out []localBackup, left int64, over bool) {
	if keep <= 0 {
		keep = 2
	}
	fulls := 0
	var cutoff time.Time
	for _, b := range all { // newest first
		if b.m.KindOf() == api.BackupManual || b.m.LevelOf() != api.LevelFull {
			continue
		}
		fulls++
		if fulls == keep {
			cutoff = b.m.StartedAt
			break
		}
	}
	doomed := map[string]bool{}
	if fulls >= keep {
		for _, b := range all {
			if b.m.KindOf() != api.BackupManual && b.m.StartedAt.Before(cutoff) {
				doomed[b.m.Prefix] = true
			}
		}
	}
	for _, b := range all {
		if !doomed[b.m.Prefix] {
			left += b.bytes
		}
	}
	if maxBytes > 0 && left > maxBytes {
		// the automatic backups left as chains, oldest first: a full one and the incrementals
		// after it (incrementals before the oldest full one go with it)
		var chains [][]localBackup
		var cur []localBackup
		for i := len(all) - 1; i >= 0; i-- {
			b := all[i]
			if b.m.KindOf() == api.BackupManual || doomed[b.m.Prefix] {
				continue
			}
			if b.m.LevelOf() == api.LevelFull && len(cur) > 0 && hasFull(cur) {
				chains, cur = append(chains, cur), nil
			}
			cur = append(cur, b)
		}
		// cur is the newest chain: it stays
		for _, c := range chains {
			if left <= maxBytes {
				break
			}
			for _, b := range c {
				doomed[b.m.Prefix] = true
				left -= b.bytes
			}
		}
		over = left > maxBytes
	}
	for _, b := range all {
		if doomed[b.m.Prefix] {
			out = append(out, b)
		}
	}
	return out, left, over
}

// hasFull says whether a chain has its full backup yet.
func hasFull(c []localBackup) bool {
	for _, b := range c {
		if b.m.LevelOf() == api.LevelFull {
			return true
		}
	}
	return false
}

// PruneResult reports a local prune.
type PruneResult struct {
	Deleted int
	Left    int64 // bytes of the backups left
	Over    bool  // they still take more than the cap: only the newest chain and manual ones are left
}

// Prune deletes the local copies of host's automatic backups beyond the newest keep full ones,
// and the oldest ones past maxBytes (0 no cap), and records each one's local copy as deleted
// by dba-agent.
func Prune(ctx context.Context, local *s3store.Store, env api.Env, host, engine string, keep int, maxBytes int64, now time.Time, record func(api.Backup)) (PruneResult, error) {
	var res PruneResult
	all, err := listLocal(ctx, local, env, host, engine)
	if err != nil {
		return res, err
	}
	doomed, left, over := pruned(all, keep, maxBytes)
	res.Left, res.Over = left, over
	// newest first: an incremental goes before the full backup it applies on
	for _, b := range doomed {
		if err := deleteLocal(ctx, local, b.m.Prefix); err != nil {
			return res, err
		}
		res.Deleted++
		if record != nil {
			record(api.Backup{ID: b.m.BackupID, Status: api.BackupOK, Manifest: markDeleted(b.m, local.Dir(), now, AgentUser)})
		}
	}
	return res, nil
}

// AgentUser is who the agent deletes local copies as.
const AgentUser = "dba-agent"

// markDeleted sets the local copy at dir deleted (adding it when the manifest predates it).
func markDeleted(m api.Manifest, dir string, at time.Time, by string) api.Manifest {
	at = at.UTC()
	cs := append([]api.ManifestCopy(nil), m.Copies...)
	found := false
	for i := range cs {
		if cs[i].Location == api.LocationLocal && cs[i].Path == dir {
			cs[i].DeletedAt, cs[i].DeletedBy, found = &at, by, true
		}
	}
	if !found {
		cs = append(cs, api.ManifestCopy{Location: api.LocationLocal, Path: dir, DeletedAt: &at, DeletedBy: by})
	}
	m.Copies = cs
	return m
}

// deleteLocal removes a local backup, manifest first (a backup without it is never restored).
func deleteLocal(ctx context.Context, local *s3store.Store, prefix string) error {
	if !strings.HasPrefix(prefix, "backups/") || !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("refusing to delete %q", prefix)
	}
	if err := local.Delete(ctx, []string{prefix + "manifest.json"}); err != nil {
		return err
	}
	objs, err := local.List(ctx, prefix)
	if err != nil {
		return err
	}
	keys := make([]string, len(objs))
	for i, o := range objs {
		keys[i] = o.Key
	}
	return local.Delete(ctx, keys)
}

// PutParts splits r into objects of at most size bytes (<prefix>part-000000<ext>, ...) and
// returns them with their sha256: one S3 upload stays far below the 10000-part limit.
func PutParts(ctx context.Context, st *s3store.Store, prefix, ext string, r io.Reader, size int64) ([]api.ManifestPart, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	var parts []api.ManifestPart
	for i := 0; ; i++ {
		if _, err := br.Peek(1); err == io.EOF {
			if i == 0 {
				return nil, errors.New("the backup tool wrote nothing")
			}
			return parts, nil
		} else if err != nil {
			return parts, err
		}
		key := fmt.Sprintf("%spart-%06d%s", prefix, i, ext)
		sum := sha256.New()
		var n countWriter
		if err := st.Put(ctx, key, io.TeeReader(io.LimitReader(br, size), io.MultiWriter(sum, &n))); err != nil {
			return parts, err
		}
		parts = append(parts, api.ManifestPart{Key: key, Size: int64(n), SHA256: hex.EncodeToString(sum.Sum(nil))})
	}
}

type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) { *c += countWriter(len(p)); return len(p), nil }

// ReadParts streams the parts in order into w, checking each one's sha256.
func ReadParts(ctx context.Context, st *s3store.Store, parts []api.ManifestPart, w io.Writer) error {
	for _, pt := range parts {
		r, err := st.Open(ctx, pt.Key)
		if err != nil {
			return fmt.Errorf("%s: %w", pt.Key, err)
		}
		sum := sha256.New()
		n, err := io.Copy(io.MultiWriter(w, sum), r)
		r.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", pt.Key, err)
		}
		if n != pt.Size || (pt.SHA256 != "" && hex.EncodeToString(sum.Sum(nil)) != pt.SHA256) {
			return fmt.Errorf("%s: size or sha256 differs from the manifest", pt.Key)
		}
	}
	return nil
}

// hostPath maps a Linux-style local path to the system drive on Windows (/backup is
// C:\backup there), so the policy default works on both (docs/windows-mssql.md 5.2).
func hostPath(dir string) string {
	if runtime.GOOS == "windows" && strings.HasPrefix(dir, "/") {
		drive := os.Getenv("SystemDrive")
		if drive == "" {
			drive = "C:"
		}
		return drive + filepath.FromSlash(dir)
	}
	return dir
}
