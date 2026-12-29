package mysql

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestParseRestore(t *testing.T) {
	job := func(p string) api.Job { return api.Job{Params: json.RawMessage(p)} }
	ok := `{"mode":"in-place","backup_id":"20261208T223327Z-4420dd"}`
	p, err := parseRestore(job(ok), api.EnvDev, "db1")
	if err != nil || p.SourceHost != "db1" || p.SourceEnv != api.EnvDev {
		t.Fatalf("%+v %v", p, err)
	}
	for _, c := range []struct{ params, want string }{
		{`{"mode":"x","backup_id":"20261208T223327Z-4420dd"}`, "params.mode"},
		{`{"mode":"in-place","backup_id":"../x"}`, "backup_id"},
		{`{"mode":"in-place","backup_id":"20261208T223327Z-4420dd","source_host":"a/b"}`, "source_host"},
		{`{"mode":"in-place","backup_id":"20261208T223327Z-4420dd","source_env":"../x"}`, "source_env"},
		{`{"mode":"partial","backup_id":"20261208T223327Z-4420dd"}`, "include"},
		{`{"mode":"partial","backup_id":"20261208T223327Z-4420dd","include":["a.b.c"]}`, "include"},
		{`{"mode":"in-place","backup_id":"20261208T223327Z-4420dd","include":["a"]}`, "only for partial"},
	} {
		if _, err := parseRestore(job(c.params), api.EnvDev, "db1"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.params, err, c.want)
		}
	}
	if _, err := parseRestore(job(`{"mode":"partial","backup_id":"20261208T223327Z-4420dd","include":["app","app.t"]}`), api.EnvDev, "db1"); err != nil {
		t.Error(err)
	}
	// table point-in-time restore (pt-binlog-backfill)
	p, err = parseRestore(job(`{"mode":"partial","backup_id":"20261208T223327Z-4420dd","include":["a.t"],"until":"2026-12-08T00:00:00Z"}`), api.EnvDev, "db1")
	if err != nil || p.Until == nil {
		t.Error(p, err)
	}
}

func TestBackfillArgs(t *testing.T) {
	if got := backfillTables([]string{"app", "shop.orders"}); got != "app.*,shop.orders" {
		t.Error(got)
	}
	until := time.Date(2026, 12, 8, 14, 5, 0, 0, time.FixedZone("KST", 9*3600))
	got := strings.Join(backfillRange([]string{"/w/mysql-bin.000007", "/w/mysql-bin.000008"}, 1234, until), " ")
	if got != "--start-file mysql-bin.000007 --start-position 1234 --stop-datetime 2026-12-08 05:05:00" {
		t.Error(got)
	}
	f := filepath.Join(t.TempDir(), "x.sql")
	sql := "-- pt-binlog-backfill to-sql\nBEGIN/*!*/;\nINSERT INTO `a`.`t` (`id`) VALUES (1)/*!*/;\n" +
		"UPDATE `a`.`t` SET `v` = 2 WHERE `id` = 1 LIMIT 1/*!*/;\nDELETE FROM `a`.`t` WHERE `id` = 1 LIMIT 1/*!*/;\nCOMMIT/*!*/;\n"
	if err := os.WriteFile(f, []byte(sql), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := countStatements(f); err != nil || n != 3 {
		t.Error(n, err)
	}
}

func TestBinlogHelpers(t *testing.T) {
	if n, ok := binlogSeq("mysql-bin.000042"); !ok || n != 42 {
		t.Error(n, ok)
	}
	if _, ok := binlogSeq("mysql-bin.index"); ok {
		t.Error("index has a sequence")
	}
	if resetBinlogSQL("8.0.40") != "RESET MASTER" || resetBinlogSQL("8.4.13") != "RESET BINARY LOGS AND GTIDS" ||
		resetBinlogSQL("9.7.0") != "RESET BINARY LOGS AND GTIDS" {
		t.Error("reset statement")
	}
}

func TestFailoverBackfillHelpers(t *testing.T) {
	out := "pt-binlog-backfill conflicts  2026-12-29 04:43:21 UTC  (read-only)\nhead\n\n" +
		"TABLE                                                        ROWS        OK   CHANGED   MISSING    EXISTS      SAME\n" +
		"shop.orders                                                     3         0         1         1         0         1\n" +
		"TOTAL                                                           3         0         1         1         0         1\n" +
		"\nOK       the target row is as the first change expects it\nconflicts: replaying changes rows changed on the target\n"
	r := conflictTable(out)
	if !strings.HasPrefix(r, "TABLE") || !strings.Contains(r, "shop.orders") || !strings.HasSuffix(r, "changed on the target") || strings.Contains(r, "OK       the") {
		t.Errorf("table: %q", r)
	}
	if got := conflictTotals(r); got != "rows 3, ok 0, changed 1, missing 1, exists 0, same 1" {
		t.Error(got)
	}
	job := func(p string) api.Job { return api.Job{Params: json.RawMessage(p)} }
	for _, c := range []struct{ params, want string }{
		{`{"engine":"mongodb","peer":"db1:3306"}`, "for mysql"},
		{`{"engine":"mysql","peer":"db1"}`, "host:port"},
		{`{"engine":"mysql","peer":"db1:3306","include":["a.b.c"]}`, "schema"},
		{`{"engine":"mysql","peer":"db1:3306"}`, "job key"},
	} {
		if _, _, err := parseFailoverBackfill(job(c.params), nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.params, err, c.want)
		}
	}
}
