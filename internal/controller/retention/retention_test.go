package retention

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/oplog"
)

var kst = time.FixedZone("KST", 9*3600)

func daily(n int, from time.Time) []api.Backup {
	var out []api.Backup
	for i := 0; i < n; i++ {
		t := from.AddDate(0, 0, -i)
		out = append(out, api.Backup{ID: t.In(kst).Format("2006-01-02"), Status: api.BackupOK,
			Manifest: api.Manifest{StartedAt: t, Consistent: true,
				Position: api.BackupPosition{ServerUUID: "u1", BinlogFile: "mysql-bin.000100"}}})
	}
	return out
}

func ids(m map[string]bool) string {
	var s []string
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return strings.Join(s, " ")
}

func TestKeep(t *testing.T) {
	// 03:00 KST every day for 120 days, newest 2026-12-09 (Wednesday)
	bs := daily(120, time.Date(2026, 12, 9, 3, 0, 0, 0, kst))
	k := Keep(bs, api.Retention{Daily: 3, Weekly: 2, Monthly: 3}, kst)
	// days 12-09, 12-08, 12-07; weeks: W50 (newest 12-09) and W49 (newest 12-06, Sunday);
	// months: 12, 11 (11-30) and 10 (10-31)
	want := "2026-10-31 2026-11-30 2026-12-06 2026-12-07 2026-12-08 2026-12-09"
	if got := ids(k); got != want {
		t.Fatalf("keep %s\nwant %s", got, want)
	}
	if got := ids(Keep(bs[:1], api.Retention{}, kst)); got != "2026-12-09" {
		t.Fatalf("newest is always kept: %s", got)
	}
	// two backups on one day: the newer one counts for that day
	two := append([]api.Backup{{ID: "late", Status: api.BackupOK, Manifest: api.Manifest{StartedAt: time.Date(2026, 12, 9, 15, 0, 0, 0, kst)}}}, bs[:2]...)
	if got := ids(Keep(two, api.Retention{Daily: 2}, kst)); got != "2026-12-08 late" {
		t.Fatalf("same day: %s", got)
	}
	failed := api.Backup{ID: "f", Status: api.BackupFailed, Manifest: api.Manifest{StartedAt: time.Date(2026, 12, 9, 4, 0, 0, 0, kst)}}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, kst)
	d := Doomed(append(bs[:5], failed), Keep(bs[:5], api.Retention{Daily: 3}, kst), now)
	if len(d) != 2 || d[0].ID != "2026-12-06" {
		t.Fatalf("doomed %+v", d)
	}
	if d := Doomed([]api.Backup{failed}, nil, now.Add(24*time.Hour)); len(d) != 1 {
		t.Fatal("old failed backup kept")
	}
}

func TestBinlogs(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	kept := daily(1, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) // oldest kept: 12-01, u1 from mysql-bin.000100
	pre := "backups/prod/db1/mysql/binlog/"
	objs := []Object{
		{pre + "u0/mysql-bin.000001", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},  // old server: goes
		{pre + "u1/mysql-bin.000099", time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)}, // before the backup: goes
		{pre + "u1/mysql-bin.000100", time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)}, // the backup's position
		{pre + "u1/mysql-bin.000101", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
	}
	got := strings.Join(Binlogs(objs, kept, 7, now), " ")
	if got != pre+"u0/mysql-bin.000001 "+pre+"u1/mysql-bin.000099" {
		t.Fatalf("%s", got)
	}
	// a recent backup: the 7 days decide
	recent := daily(1, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))
	recent[0].Manifest.Position.BinlogFile = "mysql-bin.000150"
	if got := Binlogs(objs, recent, 7, now); len(got) != 4 {
		t.Fatalf("7 days: %v", got)
	}
	if got := Binlogs(objs, nil, 30, now); len(got) != 1 || got[0] != pre+"u0/mysql-bin.000001" {
		t.Fatalf("30 days, no backups: %v", got)
	}
}

func TestOplogs(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	ts := func(d int) oplog.Timestamp { return oplog.Timestamp{T: uint32(day(d).Unix())} }
	kept := []api.Backup{{ID: "b", Status: api.BackupOK, Manifest: api.Manifest{StartedAt: day(28),
		Position: api.BackupPosition{ReplicaSetID: "r1", OplogTS: ts(28).String()}}}}
	pre := "backups/prod/db1/mongodb/oplog/"
	objs := []Object{
		{pre + "r0/" + oplog.Name(ts(1), ts(2)), day(2)},    // old replica set: goes
		{pre + "r1/" + oplog.Name(ts(26), ts(27)), day(27)}, // before the backup: goes
		{pre + "r1/" + oplog.Name(ts(27), ts(29)), day(29)}, // holds the position: stays
		{pre + "r1/" + oplog.Name(ts(29), ts(30)), day(30)}, // after: stays
	}
	got := strings.Join(Oplogs(objs, kept, 7, now), " ")
	if got != objs[0].Key+" "+objs[1].Key {
		t.Fatalf("%s", got)
	}
	if got := Oplogs(objs, nil, 7, now); len(got) != 4 {
		t.Fatalf("no backups: %v", got)
	}
}

func TestConfigHistory(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	p := "backups/prod/db1/mysql/config/my.cnf/history/"
	objs := []Object{
		{Key: p + "20251001T000000Z-aaaaaaaa.json"}, // 435 days: goes
		{Key: p + "20251002T000000Z-bbbbbbbb.json"}, // old but a kept backup names it
		{Key: p + "20251104T000000Z-cccccccc.json"}, // 400 days and a bit: goes
		{Key: p + "20251111T000000Z-dddddddd.json"}, // within 400 days
	}
	old := ConfigRule{Days: ConfigDays, Min: 1}
	got := ConfigHistory(objs, old, now, map[string]bool{p + "20251002T000000Z-bbbbbbbb.json": true}, nil)
	if strings.Join(got, ",") != p+"20251001T000000Z-aaaaaaaa.json,"+p+"20251104T000000Z-cccccccc.json" {
		t.Fatal(got)
	}
	// a file unchanged for two years keeps its only copy
	if got := ConfigHistory(objs[:1], old, now, nil, nil); len(got) != 0 {
		t.Fatal(got)
	}
	// keep_min keeps the newest copies whatever their age
	if got := ConfigHistory(objs, ConfigRule{Days: 30, Min: 2}, now, nil, nil); strings.Join(got, ",") != p+"20251001T000000Z-aaaaaaaa.json,"+p+"20251002T000000Z-bbbbbbbb.json" {
		t.Fatal(got)
	}
}

func TestConfigHistorySpecial(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	p := "backups/prod/db1/mysql/config/my.cnf/history/"
	auto1, auto2 := p+"20261201T000000Z-aaaaaaaa.json", p+"20261205T000000Z-bbbbbbbb.json"
	manLive, manGone := p+"20261202T000000Z-cccccccc.json", p+"20261203T000000Z-dddddddd.json"
	bk := p + "20261209T000000Z-eeeeeeee.json" // the newest object, but taken with a deleted backup
	objs := []Object{{Key: auto1}, {Key: auto2}, {Key: manLive}, {Key: manGone}, {Key: bk}}
	special := map[string]bool{manLive: true, manGone: true, bk: true}
	got := ConfigHistory(objs, ConfigRule{Days: 400, Min: 1}, now, map[string]bool{manLive: true}, special)
	// recent automatic copies stay; the unreferenced manual and backup copies go at once and do
	// not count as the newest copy of the file
	if strings.Join(got, ",") != manGone+","+bk {
		t.Fatal(got)
	}
	// with keep_min 1 and a short keep_days, the newest automatic copy (auto2) still stays
	if got := ConfigHistory(objs, ConfigRule{Days: 1, Min: 1}, now, map[string]bool{manLive: true}, special); strings.Join(got, ",") != auto1+","+manGone+","+bk {
		t.Fatal(got)
	}
}

func TestWithChains(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	mk := func(id, parent string, d int) api.Backup {
		return api.Backup{ID: id, Status: api.BackupOK, Manifest: api.Manifest{BackupID: id, ParentID: parent, StartedAt: t0.Add(time.Duration(d) * time.Hour)}}
	}
	bs := []api.Backup{mk("f1", "", 0), mk("i1", "f1", 1), mk("i2", "i1", 2), mk("f2", "", 3), mk("i3", "f2", 4)}
	got := WithChains(bs, map[string]bool{"i2": true, "i3": true})
	if ids(got) != "f1 f2 i1 i2 i3" {
		t.Fatalf("kept %s", ids(got))
	}
	if got := ChildrenFirst(bs); got[0].ID != "i3" || got[4].ID != "f1" {
		t.Fatalf("order %v", got)
	}
}

func TestConfigLocal(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	p := "backups/dev/h/conf/_extra/etc%2Fa/history/"
	key := func(d time.Duration) string { return configfile.HistoryKey(p, now.Add(-d), "abcdef12") }
	objs := []Object{{Key: key(5 * time.Hour)}, {Key: key(4 * time.Hour)}, {Key: key(3 * time.Hour)}, {Key: key(2 * time.Hour)},
		{Key: key(time.Hour)}, {Key: key(48 * time.Hour)}, {Key: key(30 * time.Minute)}}
	special := map[string]bool{key(48 * time.Hour): true, key(30 * time.Minute): true}
	referenced := map[string]bool{key(5 * time.Hour): true}
	got := ConfigLocal(objs, 2, now, referenced, special)
	// keep: the 2 newest automatic copies, the referenced one, the new special one
	want := []string{key(4 * time.Hour), key(3 * time.Hour), key(48 * time.Hour)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := ConfigLocal(objs[:1], 0, now, nil, nil); len(got) != 0 {
		t.Fatalf("the newest stays: %v", got)
	}
}

func TestConfigLocalCap(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 20, h, 0, 0, 0, time.UTC) }
	copies := []LocalCopy{
		{Key: "a1", Path: "/etc/a", At: at(1), Bytes: 100},
		{Key: "b1", Path: "/etc/b", At: at(2), Bytes: 100},
		{Key: "a2", Path: "/etc/a", At: at(3), Bytes: 100},
		{Key: "m1", Path: "/etc/a", At: at(4), Bytes: 100}, // manual
		{Key: "b2", Path: "/etc/b", At: at(5), Bytes: 100},
		{Key: "a3", Path: "/etc/a", At: at(6), Bytes: 100},
		{Key: "r1", Path: "/etc/b", At: at(0), Bytes: 100}, // referenced by a backup
	}
	special := map[string]bool{"m1": true}
	referenced := map[string]bool{"r1": true}
	cases := []struct {
		max    int64
		doomed []string
		want   string
		left   int64
		over   bool
	}{
		{0, nil, "", 700, false},
		{700, nil, "", 700, false},
		{500, nil, "a1,b1", 500, false},            // oldest first, whatever the file
		{450, []string{"a1"}, "b1,a2", 400, false}, // a1 already going (local_keep)
		{100, nil, "a1,b1,a2", 400, true},          // b2, a3 (newest of each file), m1 and r1 stay
	}
	for _, c := range cases {
		doomed := map[string]bool{}
		for _, k := range c.doomed {
			doomed[k] = true
		}
		got, left, over := ConfigLocalCap(copies, doomed, c.max, referenced, special)
		if strings.Join(got, ",") != c.want || left != c.left || over != c.over {
			t.Errorf("max %d doomed %v: %v left %d over %v; want %q %d %v", c.max, c.doomed, got, left, over, c.want, c.left, c.over)
		}
	}
}

func TestMSSQLLogs(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	key := func(end time.Time) string { return mssqllog.Key(mssqllog.Prefix("dev", "w", "shop"), end, "1", "2") }
	old, mid, recent := now.AddDate(0, 0, -30), now.AddDate(0, 0, -10), now.AddDate(0, 0, -1)
	objs := []Object{{Key: key(old)}, {Key: key(mid)}, {Key: key(recent)}}
	kept := []api.Backup{{Manifest: api.Manifest{StartedAt: now.AddDate(0, 0, -12), Databases: []api.ManifestDB{{Name: "shop"}}}}}
	got := MSSQLLogs(objs, kept, 7, now)
	if len(got) != 1 || got[0] != key(old) {
		t.Fatalf("got %v", got) // mid ends after the oldest kept backup started: kept
	}
}

func TestWALs(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	kept := []api.Backup{{ID: "b", Status: api.BackupOK, Manifest: api.Manifest{StartedAt: day(28), Method: api.MethodPhysical,
		Position: api.BackupPosition{SystemID: "s1", WALFile: "000000010000000000000010"}}}}
	pre := "backups/prod/db1/postgresql/wal/"
	objs := []Object{
		{pre + "s0/000000010000000000000001", day(1)},  // old cluster: goes
		{pre + "s1/00000002.history", day(1)},          // history: stays
		{pre + "s1/00000001000000000000000F", day(27)}, // before the backup's start: goes
		{pre + "s1/000000010000000000000010", day(27)}, // the backup's start: stays
		{pre + "s1/000000020000000000000011", day(29)}, // after: stays
	}
	got := strings.Join(WALs(objs, kept, 7, now), " ")
	if got != objs[0].Key+" "+objs[2].Key {
		t.Fatalf("%s", got)
	}
	if got := WALs(objs, nil, 30, now); len(got) != 1 || got[0] != objs[0].Key {
		t.Fatalf("30 days, no backups: %v", got)
	}
}
