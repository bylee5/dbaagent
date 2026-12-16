package server

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/retention"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Retention (DESIGN 8, D9): only the controller may delete from the backup bucket. Once a day
// it applies each host's GFS policy to the backup catalog and drops the binlogs no kept
// backup can use.

// RetentionStats is the outcome of the last retention pass (also exported as metrics).
type RetentionStats struct {
	At             time.Time
	Err            string
	Backups        int // backups deleted
	BinlogObjects  int // binlog files deleted
	ConfigObjects  int // config history copies deleted (DESIGN 8.2)
	TotalBackups   int // backups deleted since the controller started
	TotalBinlogs   int
	TotalConfigs   int
	CatalogBackups int // successful backups kept
}

type retentionState struct {
	mu     sync.Mutex
	bucket *s3store.Store
	last   RetentionStats
}

// SetBucket sets the backup bucket (tests; normally opened from cfg.Backup).
func (s *Server) SetBucket(b *s3store.Store) {
	s.ret.mu.Lock()
	s.ret.bucket = b
	s.ret.mu.Unlock()
}

func (s *Server) backupBucket(ctx context.Context) (*s3store.Store, error) {
	s.ret.mu.Lock()
	defer s.ret.mu.Unlock()
	if s.ret.bucket != nil {
		return s.ret.bucket, nil
	}
	if !s.cfg.Backup.Enabled() {
		return nil, nil
	}
	b, err := s3store.New(ctx, s.cfg.Backup)
	if err != nil {
		return nil, err
	}
	s.ret.bucket = b
	return b, nil
}

// requireBucket is backupBucket for the APIs that cannot work without one.
func (s *Server) requireBucket(ctx context.Context) (*s3store.Store, error) {
	b, err := s.backupBucket(ctx)
	if err == nil && b == nil {
		err = errors.New("no backup bucket in controller.yaml (backup.bucket)")
	}
	return b, err
}

func (s *Server) runRetention(ctx context.Context) {
	every := time.Duration(s.cfg.RetentionInterval)
	if every <= 0 {
		return
	}
	t := time.NewTimer(time.Minute) // not at the very start: agents report backups first
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := s.RetentionPass(ctx)
		if err != nil {
			s.log.Error("retention", "err", err)
			s.alert(api.EnvProd, notify.Warning, "backup retention failed: %v", err)
		} else if st.Backups+st.BinlogObjects+st.ConfigObjects > 0 {
			s.log.Info("retention", "backups", st.Backups, "binlog_objects", st.BinlogObjects, "config_objects", st.ConfigObjects)
		}
		t.Reset(every)
	}
}

// RetentionPass deletes what the policies no longer keep. Without a bucket it does nothing.
func (s *Server) RetentionPass(ctx context.Context) (RetentionStats, error) {
	st := RetentionStats{At: s.now()}
	err := s.retentionPass(ctx, &st)
	if err != nil {
		st.Err = err.Error()
	}
	s.ret.mu.Lock()
	st.TotalBackups = s.ret.last.TotalBackups + st.Backups
	st.TotalBinlogs = s.ret.last.TotalBinlogs + st.BinlogObjects
	st.TotalConfigs = s.ret.last.TotalConfigs + st.ConfigObjects
	s.ret.last = st
	s.ret.mu.Unlock()
	return st, err
}

func (s *Server) retentionPass(ctx context.Context, st *RetentionStats) error {
	bucket, err := s.backupBucket(ctx)
	if err != nil || bucket == nil {
		return err
	}
	all, err := s.store.ListBackups(ctx, store.BackupFilter{})
	if err != nil {
		return err
	}
	if err := s.usageSnapshot(ctx, all); err != nil {
		s.log.Warn("storage usage snapshot", "err", err)
	}
	// the copies retention deletes: S3 ones, in the default bucket (not another bucket's, after
	// a move) or a named storage; local copies are the agent's to prune (local_keep)
	mine := func(c api.ManifestCopy) bool {
		return c.Location == api.LocationS3 && (c.Storage != "" || c.Bucket == "" || c.Bucket == bucket.Bucket)
	}
	groups := map[[3]string][]api.Backup{}
	for _, b := range all {
		m := b.Manifest
		// manual backups stay until someone deletes them and pin no binary logs (D6)
		if b.Status == api.BackupDeleted || b.Kind == api.BackupManual {
			continue
		}
		s3 := false
		for _, c := range m.LiveCopies() {
			s3 = s3 || mine(c)
		}
		if !s3 && b.Status == api.BackupOK {
			continue
		}
		k := [3]string{string(m.Env), m.Hostname, m.Engine}
		groups[k] = append(groups[k], b)
	}
	var errs []string
	for k, bs := range groups {
		env, host, engine := api.Env(k[0]), k[1], k[2]
		pol, err := s.effectivePolicy(ctx, env, host, engine)
		if err != nil {
			return err
		}
		loc, err := time.LoadLocation(pol.TZ)
		if err != nil {
			loc = time.UTC
		}
		keep := retention.WithChains(bs, retention.Keep(bs, pol.Retention, loc))
		st.CatalogBackups += len(keep)
		for _, b := range retention.ChildrenFirst(retention.Doomed(bs, keep, s.now())) {
			if b.Status == api.BackupFailed && !b.Manifest.HasLive(api.LocationS3) {
				// a failed local backup: the agent deletes what it left
				if b.Manifest.HasLive(api.LocationLocal) {
					if _, err := s.localDeleteJob(ctx, []api.Backup{b}, retentionUser); err != nil {
						errs = append(errs, fmt.Sprintf("%s: %v", b.ID, err))
					}
				} else if err := s.store.MarkBackupDeleted(ctx, b.ID, s.now(), retentionUser); err != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", b.ID, err))
				}
				continue
			}
			got, objects, err := s.deleteS3Copies(ctx, b, retentionUser, mine)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", b.ID, err))
				continue
			}
			st.Backups++
			s.audit(ctx, retentionUser, "retention.backup", b.ID, b.Manifest.Env, map[string]any{"host": b.Manifest.Hostname,
				"status": b.Status, "kind": b.Kind, "objects": objects, "left": got.Manifest.LocationOf()})
		}
		var prefix string
		var pick func([]retention.Object, []api.Backup, int, time.Time) []string
		switch engine {
		case api.EngineMySQL:
			prefix, pick = fmt.Sprintf("backups/%s/%s/mysql/binlog/", env, host), retention.Binlogs
		case api.EngineMongoDB:
			prefix, pick = oplog.HostPrefix(string(env), host), retention.Oplogs
		default:
			continue
		}
		var kept []api.Backup
		for _, b := range bs {
			if keep[b.ID] {
				kept = append(kept, b)
			}
		}
		objs, err := bucket.List(ctx, prefix)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", prefix, err))
			continue
		}
		ro := make([]retention.Object, len(objs))
		for i, o := range objs {
			ro[i] = retention.Object{Key: o.Key, LastModified: o.LastModified}
		}
		doomed := pick(ro, kept, pol.BinlogDays, s.now())
		if len(doomed) == 0 {
			continue
		}
		if err := bucket.Delete(ctx, doomed); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", prefix, err))
			continue
		}
		st.BinlogObjects += len(doomed)
		s.audit(ctx, "dba-controller", "retention.binlogs", host, env, map[string]any{"engine": engine, "deleted": len(doomed), "first": doomed[0], "last": doomed[len(doomed)-1]})
	}
	if err := s.configRetention(ctx, bucket, all, st); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d deletion(s) failed: %s", len(errs), strings.Join(errs, "; "))
	}
	return nil
}

// retentionUser is who retention deletes as.
const retentionUser = "dba-controller"

// configRetention deletes copies of the configuration files (DESIGN 8.2, docs/conf-backup-redesign.md
// 9): automatic copies past the server's keep_days except its newest keep_min of each file, and
// manual or backup copies nothing names any more. The copies kept backups were taken with and
// those of live manual conf backups stay.
func (s *Server) configRetention(ctx context.Context, bucket *s3store.Store, backups []api.Backup, st *RetentionStats) error {
	referenced := map[string]bool{}
	for _, b := range backups {
		if b.Status == api.BackupDeleted {
			continue
		}
		if b.Manifest.ConfigKey != "" {
			referenced[b.Manifest.ConfigKey] = true
		}
		for _, c := range b.Manifest.ConfSet {
			referenced[c.Key] = true
		}
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return err
	}
	var errs []string
	for _, a := range agents {
		pol, err := s.effectiveConfPolicy(ctx, a.Env, a.Hostname)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", a.Hostname, err))
			continue
		}
		// what the controller knows of the host's copies: older copies are not recorded and
		// are all automatic
		var cps []api.ConfCopy
		for _, kind := range []string{api.ConfManual, api.ConfBackup} {
			k, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{Hostname: a.Hostname, Kind: kind, Live: true, All: true})
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", a.Hostname, err))
				continue
			}
			cps = append(cps, k...)
		}
		special := map[string]bool{}
		liveSet := map[string]bool{}
		for _, c := range cps {
			if c.Kind == api.ConfManual || c.Kind == api.ConfBackup {
				special[c.Key] = true
			}
			if c.SetID != "" {
				if _, ok := liveSet[c.SetID]; !ok {
					cs, err := s.store.GetConfSet(ctx, c.SetID)
					liveSet[c.SetID] = err == nil && cs.DeletedAt == nil
				}
				if liveSet[c.SetID] {
					referenced[c.Key] = true
				}
			}
		}
		rule := retention.ConfigRule{Days: pol.KeepDays, Min: pol.KeepMin}
		// a file with its own retention (docs/conf-backup-redesign.md 5.5), by its prefix
		fileRule := map[string]retention.ConfigRule{}
		for _, fr := range pol.Files {
			if fr.KeepDays == 0 && fr.KeepMin == 0 {
				continue
			}
			days, keepMin := pol.KeepOf(fr.Path)
			for _, fp := range confPrefixesOf(a, fr.Path) {
				fileRule[fp] = retention.ConfigRule{Days: days, Min: keepMin}
			}
		}
		// every file of the host: the engines' under their old prefixes, the others under conf/
		files := map[string][]retention.Object{}
		for _, prefix := range []string{configfile.Prefix(string(a.Env), a.Hostname, api.EngineMySQL),
			configfile.Prefix(string(a.Env), a.Hostname, api.EngineMongoDB), configfile.HostConfPrefix(string(a.Env), a.Hostname)} {
			objs, err := bucket.List(ctx, prefix)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", prefix, err))
				continue
			}
			for _, o := range objs {
				if !strings.Contains(o.Key, "/history/") {
					continue // current.json stays
				}
				fp := configfile.PrefixOf(o.Key)
				files[fp] = append(files[fp], retention.Object{Key: o.Key, LastModified: o.LastModified})
			}
		}
		prefixes := make([]string, 0, len(files))
		for fp := range files {
			prefixes = append(prefixes, fp)
		}
		sort.Strings(prefixes)
		for _, fp := range prefixes {
			rule := rule
			if fr, ok := fileRule[fp]; ok {
				rule = fr
			}
			doomed := retention.ConfigHistory(files[fp], rule, s.now(), referenced, special)
			if len(doomed) == 0 {
				continue
			}
			if err := bucket.Delete(ctx, doomed); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", fp, err))
				continue
			}
			if err := s.store.MarkConfCopiesDeleted(ctx, doomed, s.now()); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", fp, err))
			}
			st.ConfigObjects += len(doomed)
			s.audit(ctx, "dba-controller", "retention.config", a.Hostname, a.Env, map[string]any{"prefix": fp, "deleted": len(doomed),
				"keep_days": rule.Days, "keep_min": rule.Min, "first": doomed[0], "last": doomed[len(doomed)-1]})
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// confPrefixesOf are the bucket prefixes the copies of the file at path may be under on a host:
// an engine's server file under its engine's old prefix (the engine known from the agent's
// report or the catalog), any other file under conf/<package>/ (any package: the path names it).
func confPrefixesOf(a api.Agent, path string) []string {
	env, host := string(a.Env), a.Hostname
	engine := ""
	if a.Inventory != nil {
		for _, t := range a.Inventory.ConfFiles {
			if t.Path == path {
				engine = t.Engine
			}
		}
	}
	for _, cf := range catalog.ConfFiles {
		if engine == "" && cf.Engine != "" && cf.Path == path {
			engine = cf.Engine
		}
	}
	if engine != "" {
		return []string{configfile.Prefix(env, host, engine)}
	}
	var out []string
	for _, pkg := range append(catalog.ConfPackages(), catalog.ExtraPackage) {
		out = append(out, configfile.FilePrefix(env, host, pkg, path, ""))
	}
	return out
}
