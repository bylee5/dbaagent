package server

import (
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

func TestBinlogRanges(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	h := time.Hour
	pre := "backups/prod/db1/mysql/binlog/uuid-a/"
	objs := []s3store.Object{
		{Key: pre + "mysql-bin.000010", LastModified: t0.Add(5 * h)},
		{Key: pre + "mysql-bin.000011", LastModified: t0.Add(20 * h)},
		{Key: pre + "mysql-bin.000012", LastModified: t0.Add(30 * h)},
		// 000013 is missing: a hole
		{Key: pre + "mysql-bin.000014", LastModified: t0.Add(50 * h)},
		{Key: pre + "mysql-bin.000015", LastModified: t0.Add(60 * h)},
		{Key: "backups/prod/db1/mysql/binlog/uuid-old/mysql-bin.000001", LastModified: t0.Add(-100 * h)},
	}
	full := func(at time.Time, file string, consistent bool) api.Backup {
		return api.Backup{Status: api.BackupOK, Manifest: api.Manifest{StartedAt: at, Consistent: consistent,
			Position: api.BackupPosition{ServerUUID: "uuid-a", BinlogFile: file}}}
	}
	bs := []api.Backup{
		full(t0, "mysql-bin.000010", true),
		full(t0.Add(24*h), "mysql-bin.000012", true),
		full(t0.Add(48*h), "mysql-bin.000014", true),
		full(t0.Add(40*h), "mysql-bin.000013", false), // inconsistent: no span, no marker
	}
	info := binlogRanges(api.PITRInfo{}, objs, bs, t0.Add(-h))
	want := []api.PITRRange{{From: t0, To: t0.Add(30 * h)}, {From: t0.Add(48 * h), To: t0.Add(60 * h)}}
	if len(info.Ranges) != 2 || info.Ranges[0] != want[0] || info.Ranges[1] != want[1] {
		t.Fatalf("ranges %+v, want %+v", info.Ranges, want)
	}
	if len(info.Fulls) != 3 || !info.LastUpload.Equal(t0.Add(60*h)) {
		t.Fatalf("fulls %v, last upload %v", info.Fulls, info.LastUpload)
	}
	// the period cuts off spans that ended before it
	if info := binlogRanges(api.PITRInfo{}, objs, bs, t0.Add(40*h)); len(info.Ranges) != 1 || len(info.Fulls) != 1 {
		t.Fatalf("since: %+v", info)
	}
}

func TestOplogRanges(t *testing.T) {
	ts := func(sec uint32) oplog.Timestamp { return oplog.Timestamp{T: sec, I: 1} }
	base := uint32(1_765_000_000)
	pre := "backups/prod/m1/mongodb/oplog/rs0/"
	chunk := func(a, l uint32) s3store.Object {
		return s3store.Object{Key: pre + oplog.Name(ts(base+a), ts(base+l)), LastModified: time.Unix(int64(base+l+30), 0)}
	}
	objs := []s3store.Object{chunk(0, 100), chunk(100, 200), chunk(200, 300), chunk(400, 500)}
	b := api.Backup{Status: api.BackupOK, Manifest: api.Manifest{StartedAt: time.Unix(int64(base+50), 0),
		Position: api.BackupPosition{OplogTS: ts(base + 50).String(), ReplicaSetID: "rs0"}}}
	info := oplogRanges(api.PITRInfo{}, objs, []api.Backup{b}, time.Unix(int64(base), 0))
	if len(info.Ranges) != 1 || !info.Ranges[0].To.Equal(time.Unix(int64(base+300), 0)) {
		t.Fatalf("ranges %+v", info.Ranges)
	}
}

func TestWALRanges(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	h := time.Hour
	pre := "backups/prod/pg1/postgresql/wal/s1/"
	objs := []s3store.Object{
		{Key: pre + "000000010000000000000010", LastModified: t0.Add(h)},
		{Key: pre + "000000010000000000000011", LastModified: t0.Add(5 * h)},
		{Key: pre + "00000002.history", LastModified: t0.Add(6 * h)},
		{Key: pre + "000000020000000000000012", LastModified: t0.Add(8 * h)}, // a new timeline goes on
		// 13 is missing
		{Key: pre + "000000020000000000000014", LastModified: t0.Add(20 * h)},
	}
	full := func(at time.Time, file, method string) api.Backup {
		return api.Backup{Status: api.BackupOK, Manifest: api.Manifest{StartedAt: at, FinishedAt: at.Add(h / 2), Method: method,
			Consistent: true, Position: api.BackupPosition{SystemID: "s1", WALFile: file}}}
	}
	bs := []api.Backup{full(t0, "000000010000000000000010", api.MethodPhysical),
		full(t0.Add(2*h), "", api.MethodLogical)} // logical: no span
	info := walRanges(api.PITRInfo{}, objs, bs, t0.Add(-h))
	if len(info.Ranges) != 1 || !info.Ranges[0].From.Equal(t0.Add(h/2)) || !info.Ranges[0].To.Equal(t0.Add(8*h)) {
		t.Fatalf("ranges %+v", info.Ranges)
	}
	if len(info.Fulls) != 1 || !info.LastUpload.Equal(t0.Add(20*h)) {
		t.Fatalf("fulls %v, last %v", info.Fulls, info.LastUpload)
	}
}
