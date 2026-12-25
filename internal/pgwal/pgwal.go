// Package pgwal names PostgreSQL WAL files in the backup bucket (docs/postgresql.md 7.3). The
// agent ships them, the controller reads the spans they cover and expires them.
package pgwal

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Prefix is where the WAL files of one cluster (one system identifier) go.
func Prefix(env, host, systemID string) string {
	return fmt.Sprintf("backups/%s/%s/postgresql/wal/%s/", env, host, systemID)
}

// HostPrefix holds the WAL of every cluster a host had.
func HostPrefix(env, host string) string {
	return fmt.Sprintf("backups/%s/%s/postgresql/wal/", env, host)
}

var (
	segmentRE = regexp.MustCompile(`^[0-9A-F]{24}$`)
	historyRE = regexp.MustCompile(`^[0-9A-F]{8}\.history$`)
	backupRE  = regexp.MustCompile(`^[0-9A-F]{24}\.[0-9A-F]{8}\.backup$`)
)

// IsSegment reports whether name is a WAL segment file.
func IsSegment(name string) bool { return segmentRE.MatchString(name) }

// IsHistory reports whether name is a timeline history file.
func IsHistory(name string) bool { return historyRE.MatchString(name) }

// IsName reports whether name is a file archive_command produces.
func IsName(name string) bool {
	return segmentRE.MatchString(name) || historyRE.MatchString(name) || backupRE.MatchString(name) ||
		(strings.HasSuffix(name, ".partial") && segmentRE.MatchString(strings.TrimSuffix(name, ".partial")))
}

// Segment splits a WAL segment name into its timeline and its position in the WAL stream
// (log*256 + seg for 16 MiB segments; larger segments leave gaps in seg, which is fine for
// ordering and for spotting missing files of one cluster, whose segment size never changes).
func Segment(name string) (timeline uint32, seq uint64, ok bool) {
	if !segmentRE.MatchString(name) {
		return 0, 0, false
	}
	tl, err1 := strconv.ParseUint(name[:8], 16, 32)
	log, err2 := strconv.ParseUint(name[8:16], 16, 32)
	seg, err3 := strconv.ParseUint(name[16:], 16, 32)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, false
	}
	return uint32(tl), log*0x100 + seg, true
}

// Follows reports whether segment position b comes right after a: the next seg of the same
// log, or seg 0 of the next log (segments larger than 16 MiB end their log before seg FF).
func Follows(a, b uint64) bool {
	return b == a+1 || (b%0x100 == 0 && b/0x100 == a/0x100+1)
}
