package server

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/pgwal"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// GET /v1/pitr?host=&engine=&days=7 (docs/webui.md 7): the spans each server can be restored
// to any point of. A span starts at a consistent full backup and goes on while the shipped
// logs continue: binlog file numbers without a hole (MySQL), oplog chunks whose ends meet
// (MongoDB). Results are cached for a minute: they come from listing the bucket.

const pitrCacheFor = time.Minute

type pitrCache struct {
	mu sync.Mutex
	m  map[string]pitrCached
}

type pitrCached struct {
	at   time.Time
	info api.PITRInfo
}

func (s *Server) handlePITR(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	days := 7
	if v := q.Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			writeErr(w, http.StatusBadRequest, "days must be 1..90")
			return
		}
		days = n
	}
	ctx := r.Context()
	bucket, err := s.backupBucket(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if bucket == nil {
		writeErr(w, http.StatusServiceUnavailable, "no backup bucket is configured (backup.bucket)")
		return
	}
	backups, err := s.store.ListBackups(ctx, store.BackupFilter{Hostname: q.Get("host"), Engine: q.Get("engine"), Status: api.BackupOK})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	type key struct {
		env          api.Env
		host, engine string
	}
	groups := map[key][]api.Backup{}
	var keys []key
	for _, b := range backups {
		m := b.Manifest
		if !o.can(m.Env, api.RoleViewer) {
			continue
		}
		k := key{m.Env, m.Hostname, m.Engine}
		if groups[k] == nil {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], b)
	}
	sort.Slice(keys, func(i, j int) bool {
		if envRank(keys[i].env) != envRank(keys[j].env) {
			return envRank(keys[i].env) < envRank(keys[j].env)
		}
		return keys[i].host < keys[j].host
	})
	now := s.now()
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	out := []api.PITRInfo{}
	for _, k := range keys {
		out = append(out, s.pitrFor(ctx, bucket, k.env, k.host, k.engine, groups[k], since, now, days))
	}
	writeJSON(w, http.StatusOK, out)
}

// mssqlCoverage is the PITR reach of one SQL Server backup for the databases a restore takes
// (all when include is empty); no cache, as a restore plan reads it once.
func (s *Server) mssqlCoverage(ctx context.Context, bucket *s3store.Store, b api.Backup, include []string) api.PITRInfo {
	m := b.Manifest
	info := api.PITRInfo{Hostname: m.Hostname, Env: m.Env, Engine: m.Engine, Fulls: []time.Time{}, Ranges: []api.PITRRange{}}
	objs, err := bucket.List(ctx, mssqllog.HostPrefix(string(m.Env), m.Hostname))
	if err != nil {
		info.Error = err.Error()
		return info
	}
	return mssqlRanges(info, objs, []api.Backup{b}, m.StartedAt.Add(-time.Hour), include...)
}

func (s *Server) pitrFor(ctx context.Context, bucket *s3store.Store, env api.Env, host, engine string, bs []api.Backup, since, now time.Time, days int) api.PITRInfo {
	ck := fmt.Sprintf("%s/%s/%s/%d", env, host, engine, days)
	s.pitr.mu.Lock()
	if c, ok := s.pitr.m[ck]; ok && now.Sub(c.at) < pitrCacheFor {
		s.pitr.mu.Unlock()
		return c.info
	}
	s.pitr.mu.Unlock()

	info := api.PITRInfo{Hostname: host, Env: env, Engine: engine, Fulls: []time.Time{}, Ranges: []api.PITRRange{}}
	var prefix string
	switch engine {
	case api.EngineMySQL:
		prefix = fmt.Sprintf("backups/%s/%s/mysql/binlog/", env, host)
	case api.EngineMongoDB:
		prefix = oplog.HostPrefix(string(env), host)
	case api.EngineMSSQL:
		prefix = mssqllog.HostPrefix(string(env), host)
	case api.EnginePostgreSQL:
		prefix = pgwal.HostPrefix(string(env), host)
	default:
		info.Error = "unknown engine " + engine
		return info
	}
	objs, err := bucket.List(ctx, prefix)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	switch engine {
	case api.EngineMySQL:
		info = binlogRanges(info, objs, bs, since)
	case api.EnginePostgreSQL:
		info = walRanges(info, objs, bs, since)
	case api.EngineMSSQL:
		all := mssqlRanges(info, objs, bs, since)
		for _, db := range mssqlFullDBs(bs) {
			one := mssqlRanges(api.PITRInfo{Ranges: []api.PITRRange{}}, objs, bs, since, db)
			all.Databases = append(all.Databases, api.PITRDB{Name: db, Ranges: one.Ranges})
		}
		info = all
	default:
		info = oplogRanges(info, objs, bs, since)
	}
	s.pitr.mu.Lock()
	if s.pitr.m == nil {
		s.pitr.m = map[string]pitrCached{}
	}
	s.pitr.m[ck] = pitrCached{at: now, info: info}
	s.pitr.mu.Unlock()
	return info
}

// binlogRanges: binlog/<server_uuid>/<base>.<number>; the active file is uploaded again every
// few minutes, so its upload time is how far the logs reach.
func binlogRanges(info api.PITRInfo, objs []s3store.Object, bs []api.Backup, since time.Time) api.PITRInfo {
	type file struct {
		n  int
		at time.Time
	}
	byUUID := map[string]map[int]time.Time{}
	for _, o := range objs {
		uuid := path.Base(path.Dir(o.Key))
		name := path.Base(o.Key)
		i := strings.LastIndexByte(name, '.')
		if i < 0 {
			continue
		}
		n, err := strconv.Atoi(name[i+1:])
		if err != nil {
			continue
		}
		if byUUID[uuid] == nil {
			byUUID[uuid] = map[int]time.Time{}
		}
		byUUID[uuid][n] = o.LastModified
		if info.LastUpload == nil || o.LastModified.After(*info.LastUpload) {
			t := o.LastModified
			info.LastUpload = &t
		}
	}
	var ranges []api.PITRRange
	for _, b := range bs {
		m := b.Manifest
		if !m.Consistent {
			continue
		}
		if !m.StartedAt.Before(since) {
			info.Fulls = append(info.Fulls, m.StartedAt)
		}
		files := byUUID[m.Position.ServerUUID]
		i := strings.LastIndexByte(m.Position.BinlogFile, '.')
		if files == nil || i < 0 {
			continue
		}
		n, err := strconv.Atoi(m.Position.BinlogFile[i+1:])
		if err != nil {
			continue
		}
		end, ok := files[n]
		if !ok {
			continue
		}
		for k := n + 1; ; k++ {
			at, ok := files[k]
			if !ok {
				break
			}
			if at.After(end) {
				end = at
			}
		}
		if end.After(m.StartedAt) {
			ranges = append(ranges, api.PITRRange{From: m.StartedAt, To: end})
		}
	}
	info.Ranges = mergeRanges(ranges, since)
	sortTimes(info.Fulls)
	return info
}

// walRanges: wal/<system_id>/<segment>; the server finishes a segment at least every
// archive_timeout (5 minutes) and the agent uploads it once, so the newest upload of a chain is
// how far it reaches. A span starts at a physical backup's end (recovery needs the whole backup).
func walRanges(info api.PITRInfo, objs []s3store.Object, bs []api.Backup, since time.Time) api.PITRInfo {
	bySys := map[string]map[uint64]time.Time{}
	for _, o := range objs {
		_, seq, ok := pgwal.Segment(path.Base(o.Key))
		if !ok {
			continue
		}
		sys := path.Base(path.Dir(o.Key))
		if bySys[sys] == nil {
			bySys[sys] = map[uint64]time.Time{}
		}
		if at, ok := bySys[sys][seq]; !ok || o.LastModified.After(at) {
			bySys[sys][seq] = o.LastModified
		}
		if info.LastUpload == nil || o.LastModified.After(*info.LastUpload) {
			t := o.LastModified
			info.LastUpload = &t
		}
	}
	var ranges []api.PITRRange
	for _, b := range bs {
		m := b.Manifest
		if m.MethodOf() != api.MethodPhysical || m.Position.WALFile == "" {
			continue
		}
		if !m.StartedAt.Before(since) {
			info.Fulls = append(info.Fulls, m.StartedAt)
		}
		files := bySys[m.Position.SystemID]
		_, n, ok := pgwal.Segment(m.Position.WALFile)
		if files == nil || !ok {
			continue
		}
		seqs := make([]uint64, 0, len(files))
		for k := range files {
			if k >= n {
				seqs = append(seqs, k)
			}
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
		if len(seqs) == 0 || seqs[0] != n {
			continue
		}
		end := files[n]
		for i := 1; i < len(seqs) && pgwal.Follows(seqs[i-1], seqs[i]); i++ {
			if at := files[seqs[i]]; at.After(end) {
				end = at
			}
		}
		if end.After(m.FinishedAt) {
			ranges = append(ranges, api.PITRRange{From: m.FinishedAt, To: end})
		}
	}
	info.Ranges = mergeRanges(ranges, since)
	sortTimes(info.Fulls)
	return info
}

// oplogRanges: chunks named <after>-<last>; a chain goes on while one chunk's after is the
// previous chunk's last. The oplog timestamps say how far the logs reach.
func oplogRanges(info api.PITRInfo, objs []s3store.Object, bs []api.Backup, since time.Time) api.PITRInfo {
	type chunk struct{ after, last oplog.Timestamp }
	byRS := map[string][]chunk{}
	for _, o := range objs {
		after, last, ok := oplog.ParseName(o.Key)
		if !ok {
			continue
		}
		rs := path.Base(path.Dir(o.Key))
		byRS[rs] = append(byRS[rs], chunk{after, last})
		if info.LastUpload == nil || o.LastModified.After(*info.LastUpload) {
			t := o.LastModified
			info.LastUpload = &t
		}
	}
	var ranges []api.PITRRange
	for _, b := range bs {
		m := b.Manifest
		pos, err := oplog.Parse(m.Position.OplogTS)
		if err != nil || m.Position.ReplicaSetID == "" {
			continue
		}
		if !m.StartedAt.Before(since) {
			info.Fulls = append(info.Fulls, m.StartedAt)
		}
		next := map[oplog.Timestamp]oplog.Timestamp{} // after → last
		var cur oplog.Timestamp
		found := false
		for _, c := range byRS[m.Position.ReplicaSetID] {
			next[c.after] = c.last
			if !pos.Before(c.after) && pos.Before(c.last) {
				cur, found = c.last, true
			}
		}
		if !found {
			if l, ok := next[pos]; ok {
				cur, found = l, true
			}
		}
		if !found {
			continue
		}
		for seen := 0; seen < len(next); seen++ {
			l, ok := next[cur]
			if !ok {
				break
			}
			cur = l
		}
		if end := cur.Time(); end.After(m.StartedAt) {
			ranges = append(ranges, api.PITRRange{From: m.StartedAt, To: end})
		}
	}
	info.Ranges = mergeRanges(ranges, since)
	sortTimes(info.Fulls)
	return info
}

// mssqlRanges: a full backup reaches as far as every FULL recovery database's log chain from it
// continues (docs/windows-mssql.md 5.2); a backup without FULL databases restores its own point.
// only, when not empty, limits that to the databases a restore takes.
// mssqlFullDBs are the FULL-recovery databases of the backups, sorted.
func mssqlFullDBs(bs []api.Backup) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range bs {
		if b.Status != api.BackupOK {
			continue
		}
		for _, d := range b.Manifest.Databases {
			if d.Recovery == "FULL" && d.Name != "model" && !seen[d.Name] {
				seen[d.Name] = true
				out = append(out, d.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

func mssqlRanges(info api.PITRInfo, objs []s3store.Object, bs []api.Backup, since time.Time, only ...string) api.PITRInfo {
	want := map[string]bool{}
	for _, n := range only {
		want[n] = true
	}
	byDB := map[string][]mssqllog.Backup{}
	for _, o := range objs {
		l, ok := mssqllog.Parse(o.Key)
		if !ok {
			continue
		}
		byDB[l.DB] = append(byDB[l.DB], l)
		if info.LastUpload == nil || o.LastModified.After(*info.LastUpload) {
			t := o.LastModified
			info.LastUpload = &t
		}
	}
	for db := range byDB {
		mssqllog.Sort(byDB[db])
	}
	var ranges []api.PITRRange
	for _, b := range bs {
		m := b.Manifest
		if b.Status != api.BackupOK || len(m.Databases) == 0 {
			continue
		}
		if !m.StartedAt.Before(since) {
			info.Fulls = append(info.Fulls, m.StartedAt)
		}
		var end time.Time
		full := 0
		for _, d := range m.Databases {
			if d.Recovery != "FULL" || d.Name == "model" || (len(want) > 0 && !want[d.Name]) {
				continue
			}
			full++
			c := mssqllog.Chain(byDB[d.Name], d.LastLSN, m.FinishedAt)
			if len(c) == 0 {
				end = time.Time{}
				break
			}
			if e := c[len(c)-1].End; full == 1 || e.Before(end) {
				end = e
			}
		}
		if full > 0 && end.After(m.FinishedAt) {
			ranges = append(ranges, api.PITRRange{From: m.FinishedAt, To: end})
		}
	}
	info.Ranges = mergeRanges(ranges, since)
	sortTimes(info.Fulls)
	return info
}

// mergeRanges joins overlapping spans and drops those that end before since.
func mergeRanges(rs []api.PITRRange, since time.Time) []api.PITRRange {
	sort.Slice(rs, func(i, j int) bool { return rs[i].From.Before(rs[j].From) })
	out := []api.PITRRange{}
	for _, r := range rs {
		if r.To.Before(since) {
			continue
		}
		if n := len(out); n > 0 && !r.From.After(out[n-1].To) {
			if r.To.After(out[n-1].To) {
				out[n-1].To = r.To
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func sortTimes(ts []time.Time) {
	sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
}
