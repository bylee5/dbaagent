// Package mssqllog names SQL Server log backups in a bucket (docs/windows-mssql.md 5.2), for the
// agent that uploads them and the controller that shows PITR ranges and applies retention.
package mssqllog

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
)

// HostPrefix holds every database's log backups of a host.
func HostPrefix(env, host string) string { return fmt.Sprintf("backups/%s/%s/mssql/log/", env, host) }

// Prefix is where one database's log backups go.
func Prefix(env, host, db string) string { return HostPrefix(env, host) + db + "/" }

// Backup is one shipped log backup, parsed from its key.
type Backup struct {
	Key      string
	DB       string
	End      time.Time // backup_finish_date (UTC)
	FirstLSN string
	LastLSN  string
}

// Key is <prefix><YYYYMMDD>/<end 20060102T150405Z>_<first_lsn>_<last_lsn>.trn.
func Key(prefix string, end time.Time, first, last string) string {
	end = end.UTC()
	return fmt.Sprintf("%s%s/%s_%s_%s.trn", prefix, end.Format("20060102"), end.Format("20060102T150405Z"), first, last)
}

// Parse reads a log backup key back; DB is the directory above the day.
func Parse(key string) (Backup, bool) {
	base := path.Base(key)
	base, ok := strings.CutSuffix(base, ".trn")
	if !ok {
		return Backup{}, false
	}
	f := strings.Split(base, "_")
	if len(f) != 3 {
		return Backup{}, false
	}
	t, err := time.Parse("20060102T150405Z", f[0])
	if err != nil {
		return Backup{}, false
	}
	return Backup{Key: key, DB: path.Base(path.Dir(path.Dir(key))), End: t, FirstLSN: f[1], LastLSN: f[2]}, true
}

// Less compares numeric(25,0) LSNs given as decimal strings.
func Less(a, b string) bool {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// Sort orders log backups by first LSN.
func Sort(bs []Backup) {
	sort.Slice(bs, func(i, j int) bool { return Less(bs[i].FirstLSN, bs[j].FirstLSN) })
}

// Chain is the contiguous run of log backups that continues a full backup ending at lastLSN
// and started at after: the first covers lastLSN and each next starts where the previous
// ended. Only log backups that ended at or after the full backup started count, and of two
// that start at the same LSN the earlier one is taken: a database dropped and made again under
// the same name repeats LSNs, and its older logs must not join the chain. A log backup taken
// while the full backup ran (SQL Server allows it) may hold lastLSN and end before the full
// backup does: it is the chain's first.
func Chain(bs []Backup, lastLSN string, after time.Time) []Backup {
	after = after.Truncate(time.Second)
	byFirst := map[string][]Backup{}
	var first *Backup
	for i, b := range bs {
		if b.End.Before(after) {
			continue
		}
		byFirst[b.FirstLSN] = append(byFirst[b.FirstLSN], b)
		if Less(lastLSN, b.LastLSN) && !Less(lastLSN, b.FirstLSN) && (first == nil || b.End.Before(first.End)) {
			first = &bs[i]
		}
	}
	if first == nil {
		return nil
	}
	out := []Backup{*first}
	for len(out) <= len(bs) {
		cur := out[len(out)-1]
		var next *Backup
		for i, b := range byFirst[cur.LastLSN] {
			if !b.End.Before(cur.End) && b.Key != cur.Key && (next == nil || b.End.Before(next.End)) {
				next = &byFirst[cur.LastLSN][i]
			}
		}
		if next == nil || next.LastLSN == cur.LastLSN {
			break
		}
		out = append(out, *next)
	}
	return out
}
