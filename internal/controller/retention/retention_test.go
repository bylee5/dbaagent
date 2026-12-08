package retention

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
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
