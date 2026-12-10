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
	"github.com/bylee5/dbaagent/internal/oplog"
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
	default:
		info.Error = "unknown engine " + engine
		return info
	}
	objs, err := bucket.List(ctx, prefix)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	if engine == api.EngineMySQL {
		info = binlogRanges(info, objs, bs, since)
	} else {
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
