// Package retention decides which backups and binary logs the controller deletes (DESIGN 8,
// D9). It is pure: the server lists the bucket and the catalog, this package picks.
package retention

import (
	"fmt"
	"path"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/pgwal"
)

// Keep returns the IDs of the successful backups of one host and engine that the GFS policy
// keeps: the newest backup of each of the newest r.Daily days, r.Weekly ISO weeks and
// r.Monthly months (calendar boundaries in loc). The newest backup is always kept.
func Keep(backups []api.Backup, r api.Retention, loc *time.Location) map[string]bool {
	ok := make([]api.Backup, 0, len(backups))
	for _, b := range backups {
		if b.Status == api.BackupOK {
			ok = append(ok, b)
		}
	}
	sort.Slice(ok, func(i, j int) bool { return ok[i].Manifest.StartedAt.After(ok[j].Manifest.StartedAt) })
	keep := map[string]bool{}
	if len(ok) == 0 {
		return keep
	}
	keep[ok[0].ID] = true
	bucket := func(n int, key func(time.Time) string) {
		seen := map[string]bool{}
		for _, b := range ok {
			if len(seen) >= n {
				return
			}
			k := key(b.Manifest.StartedAt.In(loc))
			if !seen[k] {
				seen[k] = true
				keep[b.ID] = true
			}
		}
	}
	bucket(r.Daily, func(t time.Time) string { return t.Format("2006-01-02") })
	bucket(r.Weekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-W%02d", y, w) })
	bucket(r.Monthly, func(t time.Time) string { return t.Format("2006-01") })
	return keep
}

// FailedGrace is how long the objects of a failed backup stay (to look at what was dumped).
const FailedGrace = 24 * time.Hour

// Doomed returns the backups to delete: successful ones Keep does not keep, and failed ones
// older than FailedGrace.
func Doomed(backups []api.Backup, keep map[string]bool, now time.Time) []api.Backup {
	var out []api.Backup
	for _, b := range backups {
		switch {
		case b.Status == api.BackupOK && !keep[b.ID]:
			out = append(out, b)
		case b.Status == api.BackupFailed && now.Sub(b.Manifest.StartedAt) > FailedGrace:
			out = append(out, b)
		}
	}
	return out
}

// Object is a binlog object in the bucket.
type Object struct {
	Key          string
	LastModified time.Time
}

// Binlogs returns the binlog objects to delete. A file goes when it was last uploaded more
// than days ago and before the oldest kept backup started (no PITR can need it). Files of the
// oldest kept backup's server from its binlog position on are never deleted.
func Binlogs(objs []Object, kept []api.Backup, days int, now time.Time) []string {
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	var oldest *api.Manifest
	for i := range kept {
		m := &kept[i].Manifest
		if m.Consistent && m.Position.BinlogFile != "" && (oldest == nil || m.StartedAt.Before(oldest.StartedAt)) {
			oldest = m
		}
	}
	if oldest != nil && oldest.StartedAt.Before(cutoff) {
		cutoff = oldest.StartedAt
	}
	var out []string
	for _, o := range objs {
		if !o.LastModified.Before(cutoff) {
			continue
		}
		if oldest != nil && path.Base(path.Dir(o.Key)) == oldest.Position.ServerUUID && path.Base(o.Key) >= oldest.Position.BinlogFile {
			continue
		}
		out = append(out, o.Key)
	}
	return out
}

// WALs returns the PostgreSQL WAL files to delete, like Binlogs: a file goes when it was
// uploaded more than days ago and before the oldest kept physical backup started. The segments
// that backup's recovery reads (its cluster, from its start on) and every timeline history file
// stay.
func WALs(objs []Object, kept []api.Backup, days int, now time.Time) []string {
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	var oldest *api.Manifest
	for i := range kept {
		m := &kept[i].Manifest
		if m.MethodOf() == api.MethodPhysical && m.Position.WALFile != "" && (oldest == nil || m.StartedAt.Before(oldest.StartedAt)) {
			oldest = m
		}
	}
	var start uint64
	if oldest != nil {
		if oldest.StartedAt.Before(cutoff) {
			cutoff = oldest.StartedAt
		}
		_, start, _ = pgwal.Segment(oldest.Position.WALFile)
	}
	var out []string
	for _, o := range objs {
		name := path.Base(o.Key)
		if !o.LastModified.Before(cutoff) || pgwal.IsHistory(name) {
			continue
		}
		if _, seq, ok := pgwal.Segment(name); ok && oldest != nil && path.Base(path.Dir(o.Key)) == oldest.Position.SystemID && seq >= start {
			continue
		}
		out = append(out, o.Key)
	}
	return out
}

// Oplogs returns the MongoDB oplog chunks to delete, like Binlogs: a chunk goes when it was
// uploaded more than days ago and before the oldest kept backup started. The chunks of the
// oldest kept backup's replica set that end after its oplog position are never deleted.
func Oplogs(objs []Object, kept []api.Backup, days int, now time.Time) []string {
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	var oldest *api.Manifest
	var pos oplog.Timestamp
	for i := range kept {
		m := &kept[i].Manifest
		p, err := oplog.Parse(m.Position.OplogTS)
		if err != nil || m.Position.ReplicaSetID == "" {
			continue
		}
		if oldest == nil || m.StartedAt.Before(oldest.StartedAt) {
			oldest, pos = m, p
		}
	}
	if oldest != nil && oldest.StartedAt.Before(cutoff) {
		cutoff = oldest.StartedAt
	}
	var out []string
	for _, o := range objs {
		if !o.LastModified.Before(cutoff) {
			continue
		}
		if _, last, ok := oplog.ParseName(o.Key); ok && oldest != nil &&
			path.Base(path.Dir(o.Key)) == oldest.Position.ReplicaSetID && pos.Before(last) {
			continue
		}
		out = append(out, o.Key)
	}
	return out
}

// MSSQLLogs picks SQL Server log backups to delete (docs/windows-mssql.md 5.2): those that
// ended before the oldest kept full backup started and are older than days. A kept backup's
// chain starts at a log that ends after it, so it is never cut.
func MSSQLLogs(objs []Object, kept []api.Backup, days int, now time.Time) []string {
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	var oldest *api.Manifest
	for i := range kept {
		m := &kept[i].Manifest
		if len(m.Databases) == 0 {
			continue
		}
		if oldest == nil || m.StartedAt.Before(oldest.StartedAt) {
			oldest = m
		}
	}
	if oldest != nil && oldest.StartedAt.Before(cutoff) {
		cutoff = oldest.StartedAt
	}
	var out []string
	for _, o := range objs {
		l, ok := mssqllog.Parse(o.Key)
		if !ok || !l.End.Before(cutoff) {
			continue
		}
		out = append(out, o.Key)
	}
	return out
}

// ConfigDays is how long automatic copies of a configuration file are kept by default
// (DESIGN 8.2, docs/conf-backup-redesign.md 9).
const ConfigDays = 400

// ConfigRule is a server's conf retention: automatic copies older than Days go, except the
// newest Min of each file.
type ConfigRule struct {
	Days int
	Min  int
}

// ConfigHistory returns the copies of one file's history to delete. objs are the objects under
// one config/<file>/history/ prefix; referenced are the copies a kept backup or a live manual conf
// backup names; special are the copies that are not automatic (manual, or taken with a backup).
//   - an automatic copy stays when it is referenced, among the newest rule.Min automatic copies
//     (the newest describes the file now), or detected within rule.Days;
//   - a special copy stays while it is referenced and goes as soon as nothing names it.
func ConfigHistory(objs []Object, rule ConfigRule, now time.Time, referenced, special map[string]bool) []string {
	if rule.Days <= 0 {
		rule.Days = ConfigDays
	}
	if rule.Min < 1 {
		rule.Min = 1
	}
	cutoff := now.Add(-time.Duration(rule.Days) * 24 * time.Hour)
	var autos []string
	for _, o := range objs {
		if !special[o.Key] {
			autos = append(autos, o.Key)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(autos))) // keys sort by time
	newest := map[string]bool{}
	for _, k := range autos[:min(rule.Min, len(autos))] {
		newest[k] = true
	}
	var out []string
	for _, o := range objs {
		switch {
		case referenced[o.Key]:
			continue
		case special[o.Key]:
			out = append(out, o.Key)
			continue
		case newest[o.Key]:
			continue
		}
		at, ok := configfile.HistoryTime(o.Key)
		if !ok {
			at = o.LastModified
		}
		if at.Before(cutoff) {
			out = append(out, o.Key)
		}
	}
	return out
}

// ConfigLocalGrace is how long a new manual or backup copy stays local before anything must name
// it: its backup's record may arrive after the copy's.
const ConfigLocalGrace = 24 * time.Hour

// ConfigLocal returns the local copies of one file to delete (docs/conf-backup-redesign.md 9):
// the automatic copies past the newest keep (the newest always stays), and the manual or backup
// copies nothing names any more (after ConfigLocalGrace). Referenced copies stay.
func ConfigLocal(objs []Object, keep int, now time.Time, referenced, special map[string]bool) []string {
	if keep < 1 {
		keep = 1
	}
	var autos []string
	for _, o := range objs {
		if !special[o.Key] {
			autos = append(autos, o.Key)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(autos)))
	newest := map[string]bool{}
	for _, k := range autos[:min(keep, len(autos))] {
		newest[k] = true
	}
	var out []string
	for _, o := range objs {
		switch {
		case referenced[o.Key], newest[o.Key]:
			continue
		case special[o.Key]:
			at, ok := configfile.HistoryTime(o.Key)
			if !ok {
				at = o.LastModified
			}
			if now.Sub(at) < ConfigLocalGrace {
				continue
			}
		}
		out = append(out, o.Key)
	}
	return out
}

// LocalCopy is one local copy of a file: its key, file, when it was taken and its size.
type LocalCopy struct {
	Key   string
	Path  string
	At    time.Time
	Bytes int64
}

// ConfigLocalCap returns more local copies of a server to delete past maxBytes (0 no cap): the
// oldest automatic copies first, never a file's newest automatic copy, a referenced copy or a
// manual or backup one. doomed are the copies already going (ConfigLocal); left is what the
// copies kept take, and over says it is still more than maxBytes.
func ConfigLocalCap(copies []LocalCopy, doomed map[string]bool, maxBytes int64, referenced, special map[string]bool) (more []string, left int64, over bool) {
	newest := map[string]LocalCopy{}
	for _, c := range copies {
		if doomed[c.Key] {
			continue
		}
		left += c.Bytes
		if special[c.Key] {
			continue
		}
		if n, ok := newest[c.Path]; !ok || c.At.After(n.At) || (c.At.Equal(n.At) && c.Key > n.Key) {
			newest[c.Path] = c
		}
	}
	if maxBytes <= 0 || left <= maxBytes {
		return nil, left, false
	}
	var cands []LocalCopy
	for _, c := range copies {
		if doomed[c.Key] || referenced[c.Key] || special[c.Key] || newest[c.Path].Key == c.Key {
			continue
		}
		cands = append(cands, c)
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].At.Equal(cands[j].At) {
			return cands[i].At.Before(cands[j].At)
		}
		return cands[i].Key < cands[j].Key
	})
	for _, c := range cands {
		if left <= maxBytes {
			break
		}
		more = append(more, c.Key)
		left -= c.Bytes
	}
	return more, left, left > maxBytes
}

// WithChains adds to keep the backups the kept incremental ones apply on (their parents up to
// the full backup, docs/backup-redesign.md 5): an incremental backup cannot be restored without
// them.
func WithChains(backups []api.Backup, keep map[string]bool) map[string]bool {
	byID := make(map[string]api.Backup, len(backups))
	for _, b := range backups {
		byID[b.ID] = b
	}
	out := make(map[string]bool, len(keep))
	for id := range keep {
		for cur, n := id, 0; cur != "" && !out[cur] && n < 1000; n++ {
			out[cur] = true
			cur = byID[cur].Manifest.ParentID
		}
	}
	return out
}

// ChildrenFirst orders backups to delete so that an incremental one goes before its parent.
func ChildrenFirst(bs []api.Backup) []api.Backup {
	out := append([]api.Backup(nil), bs...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Manifest.StartedAt.After(out[j].Manifest.StartedAt) })
	return out
}
