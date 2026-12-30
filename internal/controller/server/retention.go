package server

import (
	"context"
	"encoding/json"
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
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/retention"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/pgwal"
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
	TotalDiag      int // diag bundles and records deleted since the controller started (docs/diag.md 7.5)
	CatalogBackups int // successful backups kept
}

type retentionState struct {
	mu     sync.Mutex
	bucket *s3store.Store
	last   RetentionStats
	// overBackups and overConf are the local directories found over their cap (host, engine
	// and path; host and path): each is alerted once until it is under again
	overBackups, overConf map[string]bool
}

// overCap records the directories over their cap now in *seen and says which are new.
func (r *retentionState) overCap(seen *map[string]bool, now map[string]bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var fresh []string
	for k := range now {
		if !(*seen)[k] {
			fresh = append(fresh, k)
		}
	}
	*seen = now
	sort.Strings(fresh)
	return fresh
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
		if n, err := s.store.PurgeAlerts(ctx, s.now().Add(-api.AlertKeepDays*24*time.Hour)); err != nil {
			s.log.Error("alert log retention", "err", err)
		} else if n > 0 {
			s.log.Info("alert log retention", "deleted", n)
		}
		if ds, err := s.DiagRetention(ctx); err != nil {
			s.log.Error("diag retention", "err", err)
		} else if n := ds.Bundles + ds.Records; n > 0 {
			s.ret.mu.Lock()
			s.ret.last.TotalDiag += n
			s.ret.mu.Unlock()
			s.log.Info("diag retention", "bundles", ds.Bundles, "records", ds.Records)
		}
		if n, err := s.LogObjectRetention(ctx); err != nil {
			s.log.Error("log object retention", "err", err)
		} else if n > 0 {
			s.log.Info("log object retention", "deleted", n)
		}
		st, err := s.RetentionPass(ctx)
		if err != nil {
			s.log.Error("retention", "err", err)
			s.alert(api.EnvProd, notify.Warning, kRetentionFailed, "DB백업 보존 계산이 실패했습니다.\n원인: %v", err)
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
	st.TotalDiag = s.ret.last.TotalDiag
	s.ret.last = st
	s.ret.mu.Unlock()
	return st, err
}

func (s *Server) retentionPass(ctx context.Context, st *RetentionStats) error {
	bucket, err := s.backupBucket(ctx)
	if err != nil {
		return err
	}
	all, err := s.store.ListBackups(ctx, store.BackupFilter{})
	if err != nil {
		return err
	}
	s.localCapAlerts(ctx, all)
	if bucket == nil { // no bucket: only the file copies kept elsewhere (named storages, local)
		return s.configRetention(ctx, nil, all, st)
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
		case api.EngineMSSQL:
			prefix, pick = mssqllog.HostPrefix(string(env), host), retention.MSSQLLogs
		case api.EnginePostgreSQL:
			prefix, pick = pgwal.HostPrefix(string(env), host), retention.WALs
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

// localCapAlerts warns of the local backup directories still over their policy's local_max_gb:
// the agent deletes the oldest automatic backups past it after each backup, but never the
// newest full one with its incrementals nor a manual backup.
func (s *Server) localCapAlerts(ctx context.Context, all []api.Backup) {
	type group struct {
		env   api.Env
		bytes int64
	}
	groups := map[[3]string]*group{} // host, engine, local path
	for _, b := range all {
		if b.Status == api.BackupDeleted {
			continue
		}
		m := b.Manifest
		for _, c := range m.LiveCopies() {
			if c.Location != api.LocationLocal {
				continue
			}
			k := [3]string{m.Hostname, m.Engine, c.Path}
			g := groups[k]
			if g == nil {
				g = &group{env: m.Env}
				groups[k] = g
			}
			g.bytes += m.StoredBytes
		}
	}
	now := map[string]bool{}
	text := map[string]func(){}
	for k, g := range groups {
		host, engine, path := k[0], k[1], k[2]
		pol, err := s.effectivePolicy(ctx, g.env, host, engine)
		if err != nil || pol.LocalMaxGB <= 0 || pol.Location == api.LocationS3 {
			continue
		}
		if p := pol.LocalPath; p != path && !(p == "" && path == api.DefaultLocalPath) {
			continue
		}
		capBytes := int64(pol.LocalMaxGB) << 30
		if g.bytes <= capBytes {
			continue
		}
		key := host + " " + engine + " " + path
		now[key] = true
		env, bytes, maxGB := g.env, g.bytes, pol.LocalMaxGB
		text[key] = func() {
			s.alertAbout(env, host+" "+engine, notify.Warning, kBackupLocalCap, "로컬 DB백업이 용량 상한을 넘었습니다.\n서버: %s (%s)\n사용: %s (%s)\n상한: %s %d\n처리: 최신 전체 DB백업과 그 증분, 수동 DB백업만 남깁니다",
				host, engine, humanBytes(bytes), path, "local_max_gb", maxGB)
		}
	}
	for _, k := range s.ret.overCap(&s.ret.overBackups, now) {
		text[k]()
	}
}

// retentionUser is who retention deletes as.
const retentionUser = "dba-controller"

// configRetention deletes copies of the configuration files (DESIGN 8.2, docs/conf-backup-redesign.md
// 9): automatic copies past the server's keep_days except its newest keep_min of each file, and
// manual or backup copies nothing names any more, in the default bucket and the named storages
// the server's copies are in; local copies past the server's local_keep go by a conf_delete job.
// The copies kept backups were taken with and those of live manual conf backups stay.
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
	over := map[string]bool{}
	text := map[string]func(){}
	if err := s.dropEmptyConfSets(ctx); err != nil {
		errs = append(errs, "empty file backups: "+err.Error())
	}
	for _, a := range agents {
		pol, err := s.effectiveConfPolicy(ctx, a.Env, a.Hostname)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", a.Hostname, err))
			continue
		}
		// what the controller knows of the host's copies: older copies are not recorded and
		// are all automatic
		rows, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{Hostname: a.Hostname, Live: true, All: true})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", a.Hostname, err))
			continue
		}
		special := map[string]bool{}
		liveSet := map[string]bool{}
		names := map[string]bool{}
		if pol.Storage != "" {
			names[pol.Storage] = true
		}
		for _, c := range rows {
			if c.HasS3() && c.Storage != "" {
				names[c.Storage] = true
			}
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
		// S3: the default bucket and every named storage the host's copies are in
		stores := []namedStore{}
		if bucket != nil {
			stores = append(stores, namedStore{"", bucket})
		}
		for _, n := range sortedKeys(names) {
			x, err := s.storeOf(ctx, api.ManifestCopy{Location: api.LocationS3, Storage: n})
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: storage %s: %v", a.Hostname, n, err))
				continue
			}
			stores = append(stores, namedStore{n, x})
		}
		for _, ns := range stores {
			errs = append(errs, s.confS3Retention(ctx, a, ns, rule, fileRule, referenced, special, st)...)
		}
		e, o := s.confLocalRetention(ctx, a, pol, rows, referenced, special)
		errs = append(errs, e...)
		if o != nil {
			key, env := a.Hostname+" "+pol.LocalPathOf(), a.Env
			over[key], text[key] = true, func() { s.alertAbout(env, key, notify.Warning, kConfLocalCap, confOverFormat, o...) }
		}
	}
	for _, k := range s.ret.overCap(&s.ret.overConf, over) {
		text[k]()
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// namedStore is an S3 store and its storage name ("" the default bucket).
type namedStore struct {
	name string
	b    *s3store.Store
}

// confS3Retention applies the S3 rules to a host's copies in one S3 store.
func (s *Server) confS3Retention(ctx context.Context, a api.Agent, ns namedStore, rule retention.ConfigRule, fileRule map[string]retention.ConfigRule,
	referenced, special map[string]bool, st *RetentionStats) []string {
	var errs []string
	// every file of the host: the engines' under their old prefixes, the others under conf/
	files := map[string][]retention.Object{}
	for _, prefix := range []string{configfile.Prefix(string(a.Env), a.Hostname, api.EngineMySQL),
		configfile.Prefix(string(a.Env), a.Hostname, api.EngineMongoDB), configfile.HostConfPrefix(string(a.Env), a.Hostname)} {
		objs, err := ns.b.List(ctx, prefix)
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
		s.keepLocalContent(ctx, ns.b, doomed)
		if err := ns.b.Delete(ctx, doomed); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", fp, err))
			continue
		}
		if err := s.store.MarkConfCopiesGone(ctx, doomed, api.LocationS3, s.now()); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", fp, err))
		}
		st.ConfigObjects += len(doomed)
		params := map[string]any{"prefix": fp, "deleted": len(doomed), "keep_days": rule.Days, "keep_min": rule.Min, "first": doomed[0], "last": doomed[len(doomed)-1]}
		if ns.name != "" {
			params["storage"] = ns.name
		}
		s.audit(ctx, "dba-controller", "retention.config", a.Hostname, a.Env, params)
	}
	return errs
}

// keepLocalContent saves the content of the copies kept locally as well before their S3 copies
// go: the controller then shows them without asking the agent.
func (s *Server) keepLocalContent(ctx context.Context, b *s3store.Store, keys []string) {
	for _, k := range keys {
		c, err := s.store.GetConfCopy(ctx, k)
		if err != nil || c.Location != api.LocationBoth || c.Snapshot != nil {
			continue
		}
		snap, err := readSnapshot(ctx, b, k)
		if err != nil {
			s.log.Warn("file copy kept locally: content not saved", "key", k, "err", err)
			continue
		}
		c.Snapshot = &snap
		if err := s.store.PutConfCopy(ctx, c); err != nil {
			s.log.Warn("file copy kept locally: content not saved", "key", k, "err", err)
		}
	}
}

// confLocalRetention asks the host to delete its local copies past local_keep (each file's
// newest automatic copies stay), the oldest automatic ones past local_max_mb (never a file's
// newest one), and the manual or backup ones nothing names any more, by one conf_delete job
// unless one has not finished yet. The job's result marks them deleted. over is the alert of
// confOverFormat is the alert of local file copies over their cap; confLocalRetention gives
// its values.
const confOverFormat = "로컬 파일백업 사본이 용량 상한을 넘었습니다.\n서버: %s\n사용: %s (%s)\n상한: %s %d\n처리: 파일마다 최신 사본과 수동·DB백업 사본만 남깁니다"

// a directory still over its cap ("" none).
func (s *Server) confLocalRetention(ctx context.Context, a api.Agent, pol api.ConfPolicy, rows []api.ConfCopy, referenced, special map[string]bool) (errs []string, over []any) {
	byPath := map[string][]retention.Object{}
	dir := map[string]string{}
	var copies []retention.LocalCopy
	sizes := confSizes(rows)
	for _, c := range rows {
		if c.HasLocal() {
			byPath[c.Path] = append(byPath[c.Path], retention.Object{Key: c.Key, LastModified: c.DetectedAt})
			dir[c.Key] = c.LocalPath
			if c.LocalPath == pol.LocalPathOf() { // the cap is the policy's directory's
				copies = append(copies, retention.LocalCopy{Key: c.Key, Path: c.Path, At: c.DetectedAt, Bytes: sizes[c.Key]})
			}
		}
	}
	var refs []api.ConfDeleteRef
	doomed := map[string]bool{}
	for _, p := range sortedKeys(byPath) {
		keys := retention.ConfigLocal(byPath[p], pol.LocalKeepOf(), s.now(), referenced, special)
		sort.Strings(keys) // oldest first
		for _, k := range keys {
			refs = append(refs, api.ConfDeleteRef{Key: k, Dir: dir[k]})
			doomed[k] = true
		}
	}
	byKeep := len(refs)
	maxBytes := int64(pol.LocalMaxMB) << 20
	more, left, isOver := retention.ConfigLocalCap(copies, doomed, maxBytes, referenced, special)
	for _, k := range more {
		refs = append(refs, api.ConfDeleteRef{Key: k, Dir: dir[k]})
	}
	if isOver {
		over = []any{a.Hostname, humanBytes(left), pol.LocalPathOf(), "local_max_mb", pol.LocalMaxMB}
	}
	if len(refs) == 0 {
		return nil, over
	}
	if recent, err := s.store.ListJobs(ctx, store.JobFilter{AgentID: a.ID, Limit: 200}); err == nil {
		for _, j := range recent {
			if j.Type == policy.JobConfDelete && !j.State.Terminal() {
				return nil, over // the last one has not finished yet
			}
		}
	}
	if _, err := s.confDeleteJob(ctx, a, refs, retentionUser); err != nil {
		return []string{fmt.Sprintf("%s: local file copies: %v", a.Hostname, err)}, over
	}
	detail := map[string]any{"location": api.LocationLocal, "deleting": len(refs),
		"local_keep": pol.LocalKeepOf(), "first": refs[0].Key, "last": refs[len(refs)-1].Key}
	if len(more) > 0 {
		detail["by_local_max_mb"], detail["local_max_mb"], detail["by_local_keep"] = len(more), pol.LocalMaxMB, byKeep
	}
	s.audit(ctx, retentionUser, "retention.config", a.Hostname, a.Env, detail)
	return nil, over
}

// confSizes are the sizes of the local copies. A copy recorded before sizes has none: its own
// content when the controller keeps it, else the average known size of the file's copies (of
// the server's copies, without any of the file).
func confSizes(rows []api.ConfCopy) map[string]int64 {
	out := map[string]int64{}
	type avg struct{ sum, n int64 }
	byPath := map[string]*avg{}
	var all avg
	for _, c := range rows {
		n := c.Bytes
		if n <= 0 && c.Snapshot != nil {
			raw, _ := json.MarshalIndent(c.Snapshot, "", "  ")
			n = int64(len(raw))
		}
		if n <= 0 {
			continue
		}
		out[c.Key] = n
		if byPath[c.Path] == nil {
			byPath[c.Path] = &avg{}
		}
		byPath[c.Path].sum += n
		byPath[c.Path].n++
		all.sum += n
		all.n++
	}
	for _, c := range rows {
		if _, ok := out[c.Key]; ok {
			continue
		}
		if a := byPath[c.Path]; a != nil {
			out[c.Key] = a.sum / a.n
		} else if all.n > 0 {
			out[c.Key] = all.sum / all.n
		}
	}
	return out
}

// confDeleteJob asks a host to delete local copies (at most 1000 per job).
func (s *Server) confDeleteJob(ctx context.Context, a api.Agent, refs []api.ConfDeleteRef, by string) (api.Job, error) {
	if len(refs) > 1000 {
		refs = refs[:1000] // the rest next time
	}
	params, _ := json.Marshal(api.ConfDeleteParams{Copies: refs})
	return s.createInternalJob(ctx, a, policy.JobConfDelete, params, by)
}

// confDeleted marks the local copies a conf_delete job deleted.
func (s *Server) confDeleted(ctx context.Context, j api.Job) {
	var res api.ConfDeleteResult
	if err := json.Unmarshal(j.Result, &res); err != nil || len(res.Deleted) == 0 {
		return
	}
	own := fmt.Sprintf("backups/%s/%s/", j.Env, j.Hostname)
	var keys []string
	for _, k := range res.Deleted {
		if strings.HasPrefix(k, own) {
			keys = append(keys, k)
		}
	}
	if err := s.store.MarkConfCopiesGone(ctx, keys, api.LocationLocal, s.now()); err != nil {
		s.log.Warn("conf_delete: copies not marked deleted", "job", j.ID, "err", err)
	}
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

// sortedKeys are the keys of m in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dropEmptyConfSets deletes the manual file backups that will never get a copy: their job
// (a conf restore stopped by its checks, a change's first step that failed) ended without
// success over an hour ago, so a late report has had time to arrive.
func (s *Server) dropEmptyConfSets(ctx context.Context) error {
	sets, err := s.store.ListConfSets(ctx, store.ConfSetFilter{Live: true, Limit: 10000})
	if err != nil {
		return err
	}
	now := s.now()
	for _, cs := range sets {
		if cs.JobID == "" {
			continue
		}
		j, err := s.store.GetJob(ctx, cs.JobID)
		// A conf restore that succeeded without a copy found the file already the copy and wrote
		// nothing; a conf_backup step of a change that succeeded empty stays, as its record.
		if err != nil || !j.State.Terminal() || (j.State == api.JobSucceeded && j.Type != "conf_restore") ||
			j.FinishedAt == nil || now.Sub(*j.FinishedAt) < time.Hour {
			continue
		}
		cps, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{SetID: cs.ID})
		if err != nil {
			return err
		}
		if len(cps) > 0 {
			continue
		}
		if err := s.store.MarkConfSetDeleted(ctx, cs.ID, "retention", now); err != nil {
			return err
		}
		reason := "job " + cs.JobID + " ended " + string(j.State) + " without a copy"
		if j.State == api.JobSucceeded {
			reason = "job " + cs.JobID + " found the file already the copy"
		}
		s.audit(ctx, "retention", "conf.backup.delete", cs.ID, cs.Env, map[string]any{"host": cs.Hostname, "note": cs.Note, "reason": reason})
	}
	return nil
}
