// Package oplog names the MongoDB oplog chunks in the backup bucket (DESIGN 7.8, 8). The
// agent writes them, the agent's restore and the controller's retention read their names, so
// the format lives here, without dependencies.
//
//	backups/<env>/<host>/mongodb/oplog/<replicaSetId>/<after>-<last>.bson.gz
//
// A chunk holds, gzipped and concatenated as BSON, the oplog entries with after < ts <= last.
// The next chunk of the same replica set starts after this one's last, so a gap shows in the
// names. replicaSetId changes when the replica set is initiated again (restore, reinstall).
package oplog

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Timestamp is a BSON timestamp: seconds since the epoch and an ordinal within the second.
type Timestamp struct {
	T uint32 `json:"t"`
	I uint32 `json:"i"`
}

// String is fixed-width so that names sort in time order.
func (ts Timestamp) String() string { return fmt.Sprintf("%010d.%010d", ts.T, ts.I) }

// Arg is the form mongorestore --oplogLimit takes.
func (ts Timestamp) Arg() string { return fmt.Sprintf("%d:%d", ts.T, ts.I) }

// Time is the wall-clock second of the timestamp.
func (ts Timestamp) Time() time.Time { return time.Unix(int64(ts.T), 0).UTC() }

// Before orders timestamps.
func (ts Timestamp) Before(o Timestamp) bool { return ts.T < o.T || (ts.T == o.T && ts.I < o.I) }

// IsZero reports the zero timestamp.
func (ts Timestamp) IsZero() bool { return ts.T == 0 && ts.I == 0 }

// Prev is the timestamp just before ts.
func (ts Timestamp) Prev() Timestamp {
	if ts.I > 0 {
		return Timestamp{ts.T, ts.I - 1}
	}
	if ts.T == 0 {
		return ts
	}
	return Timestamp{ts.T - 1, ^uint32(0)}
}

// Parse reads String's form ("0001733712000.0000000001") or "t:i".
func Parse(s string) (Timestamp, error) {
	sep := "."
	if strings.Contains(s, ":") {
		sep = ":"
	}
	a, b, ok := strings.Cut(s, sep)
	if !ok {
		return Timestamp{}, fmt.Errorf("oplog timestamp %q: want t.i", s)
	}
	t, err1 := strconv.ParseUint(a, 10, 32)
	i, err2 := strconv.ParseUint(b, 10, 32)
	if err1 != nil || err2 != nil {
		return Timestamp{}, fmt.Errorf("oplog timestamp %q: want t.i", s)
	}
	return Timestamp{uint32(t), uint32(i)}, nil
}

// Prefix is where the oplog chunks of one replica set go.
func Prefix(env, host, replicaSetID string) string {
	return fmt.Sprintf("backups/%s/%s/mongodb/oplog/%s/", env, host, replicaSetID)
}

// HostPrefix holds the chunks of every replica set a host had.
func HostPrefix(env, host string) string {
	return fmt.Sprintf("backups/%s/%s/mongodb/oplog/", env, host)
}

const suffix = ".bson.gz"

// Name is a chunk's object name (without the prefix).
func Name(after, last Timestamp) string { return after.String() + "-" + last.String() + suffix }

// ParseName reads a chunk's object name (the last path element of its key).
func ParseName(name string) (after, last Timestamp, ok bool) {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	base, found := strings.CutSuffix(name, suffix)
	if !found {
		return after, last, false
	}
	a, l, found := strings.Cut(base, "-")
	if !found {
		return after, last, false
	}
	var err error
	if after, err = Parse(a); err != nil {
		return after, last, false
	}
	if last, err = Parse(l); err != nil {
		return after, last, false
	}
	return after, last, after.Before(last)
}
