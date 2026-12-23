package logparse

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"
)

// readBinlog runs a file through a summary, closing every minute at the end.
func readBinlog(t *testing.T, s *BinlogSummary, name string) []Row {
	t.Helper()
	p := replication.NewBinlogParser()
	p.SetVerifyChecksum(false)
	var out []Row
	path := filepath.Join("testdata", "binlog", name)
	err := p.ParseFile(path, 4, func(ev *replication.BinlogEvent) error {
		start := int64(ev.Header.LogPos) - int64(ev.Header.EventSize)
		out = append(out, s.Add(ev, BinlogPos{File: name, Off: start})...)
		return nil
	})
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("%s: %v", name, err)
	}
	return append(out, s.CloseMinutes(time.Now().Add(time.Hour), true)...)
}

func changeRows(rows []Row) []*ChangeRow {
	var out []*ChangeRow
	for _, r := range rows {
		out = append(out, r.(*ChangeRow))
	}
	return out
}

func TestBinlogSummary(t *testing.T) {
	s := &BinlogSummary{Env: "prod", Host: "db-prod-01", Source: "mysql_binlog", Managed: true}
	rows := changeRows(readBinlog(t, s, "mysql97-gtid.000001"))
	sum := map[string]uint64{}
	var sec, ddl, big []*ChangeRow
	ids := map[uint64]bool{}
	for _, r := range rows {
		if ids[r.RowID] {
			t.Errorf("duplicate row_id %+v", r)
		}
		ids[r.RowID] = true
		if strings.Contains(r.Statement, "S3cret") || strings.Contains(r.Statement, "n3w-Secret") || strings.Contains(r.Statement, "x-Secret9") || strings.Contains(r.Statement, "$A$") {
			t.Errorf("password left in %q", r.Statement)
		}
		switch r.Kind {
		case ChangeSummary:
			sum[r.DB+"."+r.Object+" "+r.Op] += r.Rows
		case ChangeSecurity:
			sec = append(sec, r)
		case ChangeDDL:
			ddl = append(ddl, r)
		case ChangeBigTxn:
			big = append(big, r)
		}
	}
	want := map[string]uint64{"shop.t insert": 3, "shop.t update": 2, "shop.t delete": 1, "shop.big insert": 12000, "mysql.user update": 1}
	for k, n := range want {
		if sum[k] != n {
			t.Errorf("summary %s = %d, want %d (all %v)", k, sum[k], n, sum)
		}
	}
	cats := map[string]int{}
	for _, r := range sec {
		cats[r.Category]++
		t.Logf("security %s %s.%s conn=%d pos=%s %q", r.Category, r.DB, r.Object, r.ConnID, r.Pos, r.Statement)
		if r.ConnID == 0 {
			t.Errorf("no thread id: %+v", r)
		}
	}
	// CREATE USER, GRANT, ALTER USER, SET PASSWORD | DROP TABLE, TRUNCATE, RENAME, DROP DATABASE | trigger | mysql.user write
	if cats[CatDCL] != 4 || cats[CatDestroy] != 4 || cats[CatRoutine] != 1 || cats[CatSystemTable] != 1 {
		t.Errorf("security categories %v", cats)
	}
	for _, r := range ddl {
		t.Logf("ddl %s.%s %q", r.DB, r.Object, r.Statement)
	}
	if len(ddl) < 4 { // CREATE DATABASE, CREATE TABLE x3, FLUSH PRIVILEGES?
		t.Errorf("ddl rows %d", len(ddl))
	}
	if len(big) != 1 || big[0].Rows != 12000 || big[0].Object != "big" {
		t.Errorf("big transactions %+v", big)
	}
	for _, r := range rows {
		if r.Kind == ChangeSecurity && r.Category == CatDCL && strings.HasPrefix(r.Statement, "CREATE USER") && !strings.Contains(r.Statement, "'***'") {
			t.Errorf("not redacted: %q", r.Statement)
		}
	}
	// the same file again gives the same row ids
	s2 := &BinlogSummary{Env: "prod", Host: "db-prod-01", Source: "mysql_binlog", Managed: true}
	again := changeRows(readBinlog(t, s2, "mysql97-gtid.000001"))
	for _, r := range again {
		if !ids[r.RowID] {
			t.Errorf("row id changed on re-read: %+v", r)
		}
	}
}

func TestBinlogCompressedAndVersions(t *testing.T) {
	s := &BinlogSummary{Env: "dev", Host: "h", Source: "mysql_binlog"}
	rows := changeRows(readBinlog(t, s, "mysql97-compressed.000002"))
	sum := map[string]uint64{}
	for _, r := range rows {
		if r.Kind == ChangeSummary {
			sum[r.DB+"."+r.Object+" "+r.Op] += r.Rows
		}
	}
	if sum["zz.c insert"] != 4 || sum["zz.c delete"] != 2 {
		t.Errorf("compressed transactions: %v", sum)
	}
	for _, name := range []string{"mysql97-bin.000004", "mysql2610-bin.000007"} {
		if _, err := os.Stat(filepath.Join("testdata", "binlog", name)); err != nil {
			continue
		}
		s := &BinlogSummary{Env: "dev", Host: "h", Source: "mysql_binlog"}
		rows := readBinlog(t, s, name)
		t.Logf("%s: %d rows", name, len(rows))
	}
}

func TestBinlogMinutesAndResume(t *testing.T) {
	// two transactions a minute apart: the first minute closes when the second begins; Resume
	// points at the first transaction of the open minute
	s := &BinlogSummary{Env: "dev", Host: "h", Source: "mysql_binlog"}
	t0 := time.Date(2026, 12, 23, 1, 0, 10, 0, time.UTC)
	gtid := func(at time.Time) *replication.BinlogEvent {
		return &replication.BinlogEvent{Header: &replication.EventHeader{Timestamp: uint32(at.Unix()), EventType: replication.GTID_EVENT},
			Event: &replication.GTIDEvent{ImmediateCommitTimestamp: uint64(at.UnixMicro())}}
	}
	rowsEv := func(at time.Time, n int) *replication.BinlogEvent {
		r := make([][]interface{}, n)
		return &replication.BinlogEvent{Header: &replication.EventHeader{Timestamp: uint32(at.Unix()), EventType: replication.WRITE_ROWS_EVENTv2, EventSize: 100},
			Event: &replication.RowsEvent{Table: &replication.TableMapEvent{Schema: []byte("d"), Table: []byte("t")}, Rows: r}}
	}
	xid := &replication.BinlogEvent{Header: &replication.EventHeader{EventType: replication.XID_EVENT}, Event: &replication.XIDEvent{}}
	at := func(o int64) BinlogPos { return BinlogPos{File: "b.1", Off: o} }
	s.Add(gtid(t0), at(100))
	s.Add(rowsEv(t0, 5), at(150))
	s.Add(xid, at(250))
	if r := s.CloseMinutes(t0.Add(30*time.Second), false); len(r) != 0 {
		t.Fatalf("closed early: %v", r)
	}
	if got := s.Resume(at(300)); got.Off != 100 {
		t.Fatalf("resume %v", got)
	}
	t1 := t0.Add(time.Minute)
	s.Add(gtid(t1), at(300))
	s.Add(rowsEv(t1, 2), at(350))
	r := s.CloseMinutes(t1, false)
	if len(r) != 1 || r[0].(*ChangeRow).Rows != 5 {
		t.Fatalf("first minute %v", r)
	}
	if got := s.Resume(at(400)); got.Off != 300 {
		t.Fatalf("resume in a transaction %v", got)
	}
	// after a restart with LastClosed, a late transaction of a sent minute goes to the next one
	s2 := &BinlogSummary{Env: "dev", Host: "h", Source: "mysql_binlog", LastClosed: s.LastClosed}
	s2.Add(gtid(t0.Add(5*time.Second)), at(300))
	s2.Add(rowsEv(t0, 1), at(350))
	s2.Add(xid, at(450))
	r = s2.CloseMinutes(t1.Add(5*time.Minute), true)
	if len(r) != 1 || !r[0].Base().TS.Time.Equal(t1.Truncate(time.Minute)) {
		t.Fatalf("late transaction minute: %+v", r)
	}
}

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"CREATE USER 'a'@'%' IDENTIFIED BY 'p@ss'":                                   "CREATE USER 'a'@'%' IDENTIFIED BY '***'",
		"CREATE USER 'a'@'%' IDENTIFIED WITH 'caching_sha2_password' AS '$A$005$xx'": "CREATE USER 'a'@'%' IDENTIFIED WITH 'caching_sha2_password' AS '***'",
		"ALTER USER 'a'@'%' IDENTIFIED WITH 'caching_sha2_password' AS 0x2441243030": "ALTER USER 'a'@'%' IDENTIFIED WITH 'caching_sha2_password' AS '***'",
		"ALTER USER a IDENTIFIED BY 'new' REPLACE 'old'":                             "ALTER USER a IDENTIFIED BY '***' REPLACE '***'",
		"SET PASSWORD FOR 'a'@'%' = 'x'":                                             "SET PASSWORD FOR 'a'@'%' = '***'",
		"SET PASSWORD = PASSWORD('x')":                                               "SET PASSWORD = PASSWORD('***')",
		"ALTER ROLE app WITH ENCRYPTED PASSWORD 'secret'":                            "ALTER ROLE app WITH ENCRYPTED PASSWORD '***'",
		"SELECT * FROM t WHERE c = 'REPLACE ''x'''":                                  "SELECT * FROM t WHERE c = 'REPLACE ''x'''",
		"UPDATE t SET note='my password is fine'":                                    "UPDATE t SET note='my password is fine'",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
