package server

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// LogObjectRetention deletes uploaded log objects (backups/<env>/<host>/logs/<type>/, 3.5.2)
// older than log.s3_keep_days that an upload source has read: the key is at or before its
// position, or among the keys it finished. Objects no source has read stay. It returns how many
// it deleted.
func (s *Server) LogObjectRetention(ctx context.Context) (int, error) {
	keep := s.cfg.Log.S3KeepDays
	if !s.logOn() || keep <= 0 {
		return 0, nil
	}
	b, err := s.backupBucket(ctx)
	if err != nil || b == nil {
		return 0, err
	}
	srcs, err := s.store.ListLogSources(ctx)
	if err != nil {
		return 0, err
	}
	type read struct {
		last string
		done map[string]bool
	}
	pos := map[string][]read{} // "<env>/<host>/<type>" → positions of upload sources
	for _, src := range srcs {
		if src.Kind != api.LogKindUpload || src.Location.Bucket != "" {
			continue // only sources that read this bucket
		}
		key := api.LogSourceKey(src.Kind, src.Name)
		cs, err := s.store.ListLogCursors(ctx, key+"/")
		if err != nil {
			return 0, err
		}
		for _, c := range cs {
			var cur struct {
				Last string            `json:"last"`
				Done map[string]string `json:"done"`
				Key  string            `json:"key"`
			}
			if json.Unmarshal(c.Cursor, &cur) != nil {
				continue
			}
			r := read{last: cur.Last, done: map[string]bool{}}
			for k := range cur.Done {
				r.done[k] = true
			}
			if cur.Key != "" && cur.Key <= r.last {
				r.last = "" // an object is being read again: wait until it is done
			}
			stream := strings.TrimPrefix(c.Source, key+"/")
			pos[stream] = append(pos[stream], r)
		}
	}
	if len(pos) == 0 {
		return 0, nil
	}
	cutoff := s.now().Add(-time.Duration(keep) * 24 * time.Hour)
	n := 0
	for stream, rs := range pos {
		parts := strings.SplitN(stream, "/", 3) // env, host, type
		if len(parts) != 3 {
			continue
		}
		prefix := "backups/" + parts[0] + "/" + parts[1] + "/logs/" + parts[2] + "/"
		objs, err := b.List(ctx, prefix)
		if err != nil {
			return n, err
		}
		var del []string
		for _, o := range objs {
			if !o.LastModified.Before(cutoff) {
				continue
			}
			for _, r := range rs {
				if r.done[o.Key] || (r.last != "" && o.Key <= r.last) {
					del = append(del, o.Key)
					break
				}
			}
		}
		for i := 0; i < len(del); i += 1000 {
			j := min(i+1000, len(del))
			if err := b.Delete(ctx, del[i:j]); err != nil {
				return n, err
			}
			n += j - i
		}
	}
	return n, nil
}
