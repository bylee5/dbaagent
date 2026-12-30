package logparse

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rsrc(name, format, engine string) Source {
	return Source{Env: "prod", Host: "rds-1", Engine: engine, Name: name, Format: format,
		Attrs: map[string]string{"rds_instance": "rds-1", "service": "rds"}}
}

// parseText frames and parses text the way the S3 reader does.
func parseText(t *testing.T, text string, src Source) (rows []Row, failed int) {
	t.Helper()
	p, err := NewParser(src)
	if err != nil {
		t.Fatal(err)
	}
	fr := NewFramer(src.Format)
	emit := func(x Frame) {
		rs, ok := p.Parse(Record{Key: "k:" + time.Duration(x.Offset).String(), Text: x.Text, Truncated: x.Truncated,
			Time: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)})
		if !ok {
			failed++
			t.Logf("parse failed at %d: %.120q", x.Offset, x.Text)
		}
		for _, r := range rs {
			Normalize(r)
		}
		rows = append(rows, rs...)
	}
	var off int64
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if x, ok := fr.Push(strings.TrimSuffix(l, "\r"), off); ok {
			emit(x)
		}
		off += int64(len(l)) + 1
	}
	if x, ok := fr.Flush(); ok {
		emit(x)
	}
	return rows, failed
}

func readTestdata(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", p))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPostgreSQL(t *testing.T) {
	rows, failed := parseText(t, string(readTestdata(t, "synth-postgres/postgresql.log")), rsrc("rds:pg", FormatPostgreSQL, "postgresql"))
	if failed != 0 {
		t.Fatalf("%d records failed", failed)
	}
	checkIDs(t, rows)
	tb := byTable(rows)
	if len(tb[TableSlow]) != 2 {
		t.Fatalf("slow rows = %d", len(tb[TableSlow]))
	}
	s := tb[TableSlow][1].(*SlowRow)
	if s.DurationMS != 1500.001 || s.User != "app" || s.DB != "appdb" || s.Client != "10.3.0.7" || s.Op != "update" ||
		!strings.Contains(s.Query, "WHERE id = $2") || s.Fingerprint != "update accounts set balance = balance ? ? where id = ?" {
		t.Errorf("slow = %+v", s)
	}
	var failedConn, connect bool
	for _, r := range tb[TableQuery] {
		q := r.(*QueryRow)
		if q.Op == OpFailedConnect && q.User == "app" && q.Client == "10.3.0.8" && q.Retcode == 28 {
			failedConn = true
		}
		if q.Op == "CONNECT" {
			connect = true
		}
	}
	if !failedConn {
		t.Errorf("no FAILED_CONNECT in %+v", tb[TableQuery])
	}
	_ = connect
	var errRow *LogRow
	for _, r := range tb[TableLogs] {
		if l := r.(*LogRow); l.Code == "ERROR" {
			errRow = l
		}
	}
	if errRow == nil || errRow.Level != "error" || errRow.Attrs["rds_instance"] != "rds-1" || errRow.Attrs["pid"] != "24011" {
		t.Errorf("error row = %+v", errRow)
	}
}

func TestPostgreSQLStatementAndAudit(t *testing.T) {
	in := `2026-12-23 01:00:00 UTC:10.0.0.1(5000):u1@d1:[10]:LOG:  statement: DELETE FROM t WHERE id = 3
2026-12-23 01:00:01 UTC:10.0.0.1(5000):u1@d1:[10]:LOG:  AUDIT: SESSION,1,1,DDL,DROP TABLE,TABLE,public.t2,"DROP TABLE t2",<not logged>
2026-12-23 01:00:02 UTC:10.0.0.2(5001):u2@d2:[11]:LOG:  connection authorized: user=u2 database=d2 SSL enabled
2026-12-23 01:00:03 UTC:10.0.0.3(5002):u3@d3:[12]:FATAL:  no pg_hba.conf entry for host "10.0.0.3", user "u3", database "d3", no encryption
`
	rows, failed := parseText(t, in, rsrc("rds:pg", FormatPostgreSQL, "postgresql"))
	if failed != 0 {
		t.Fatal("failed")
	}
	var ops []string
	for _, r := range byTable(rows)[TableQuery] {
		q := r.(*QueryRow)
		ops = append(ops, q.Kind+"/"+q.Op+"/"+q.User+"/"+q.Object)
	}
	want := "general/delete/u1/ audit/DROP TABLE/u1/public.t2 audit/CONNECT/u2/ audit/FAILED_CONNECT/u3/"
	if strings.Join(ops, " ") != want {
		t.Errorf("ops = %q", strings.Join(ops, " "))
	}
}

func TestMSSQLError(t *testing.T) {
	text := DecodeText(readTestdata(t, "synth-mssql/ERRORLOG"), "")
	if strings.ContainsRune(text, 0) || !strings.HasPrefix(text, "2026-12-23") {
		t.Fatalf("decode: %.80q", text)
	}
	s := rsrc("ec2:win", FormatMSSQLError, "mssql")
	s.Attrs = nil
	rows, failed := parseText(t, text, s)
	if failed != 0 {
		t.Fatalf("%d failed", failed)
	}
	checkIDs(t, rows)
	tb := byTable(rows)
	if len(tb[TableQuery]) != 1 {
		t.Fatalf("query rows = %+v", tb[TableQuery])
	}
	q := tb[TableQuery][0].(*QueryRow)
	if q.Op != OpFailedConnect || q.User != "sa" || q.Client != "10.4.0.12" || q.Retcode != 18456 {
		t.Errorf("login failed = %+v", q)
	}
	var lv string
	for _, r := range tb[TableLogs] {
		if l := r.(*LogRow); l.Code == "18456" {
			lv = l.Level + "/" + l.Component
		}
	}
	if lv != "warning/Logon" {
		t.Errorf("18456 level = %q", lv)
	}
}

func TestMSSQLAgentAndAudit(t *testing.T) {
	rows, failed := parseText(t, "2026-12-23 02:00:00 - ! [298] SQLServer Error: 18456, Login failed\n2026-12-23 02:00:01 - ? [393] Waiting for SQL Server to recover\n",
		rsrc("ec2:win", FormatMSSQLAgent, "mssql"))
	if failed != 0 || len(rows) != 2 || rows[0].(*LogRow).Level != "error" || rows[0].(*LogRow).Code != "298" {
		t.Fatalf("agent rows = %+v", rows)
	}
	p, _ := NewParser(rsrc("rds:mssql-audit", FormatMSSQLAudit, "mssql"))
	var got []string
	for i, l := range strings.Split(strings.TrimSpace(string(readTestdata(t, "synth-mssql/audit.jsonl"))), "\n") {
		rs, ok := p.Parse(Record{Key: string(rune('a' + i)), Text: l})
		if !ok {
			t.Fatalf("line %d failed", i)
		}
		q := rs[0].(*QueryRow)
		got = append(got, q.Op+"/"+q.User)
		if i == 0 && (q.Retcode != 18456 || q.Client != "10.4.0.12" || q.TS.Year() != 2026) {
			t.Errorf("audit[0] = %+v", q)
		}
	}
	if got[0] != "FAILED_CONNECT/sa" || got[1] != "CONNECT/game_app" {
		t.Errorf("audit = %v", got)
	}
}

func TestSyslogAndWindows(t *testing.T) {
	rows, failed := parseText(t, "Dec 23 03:00:00 ip-10-0-0-1 kernel: Out of memory: Killed process 123 (mysqld)\nDec 23 03:00:01 ip-10-0-0-1 systemd[1]: Started foo.\n  continued\n",
		rsrc("ec2:x", FormatSyslog, "mysql"))
	if failed != 0 || len(rows) != 2 {
		t.Fatalf("syslog rows = %+v", rows)
	}
	l := rows[1].(*LogRow)
	if l.Component != "systemd" || l.Attrs["pid"] != "1" || !strings.HasSuffix(l.Message, "continued") || l.TS.Year() != 2026 {
		t.Errorf("syslog = %+v", l)
	}
	ev := `<Event xmlns='http://schemas.microsoft.com/win/2004/08/events/event'><System><Provider Name='MSSQLSERVER'/><EventID Qualifiers='49152'>17063</EventID><Level>2</Level><TimeCreated SystemTime='2026-12-23T03:00:02.1234567Z'/><EventRecordID>9912</EventRecordID><Channel>Application</Channel><Computer>WIN-DB01</Computer></System><EventData><Data>Error: 50000 Severity: 16 State: 1 boom</Data></EventData><RenderingInfo Culture='en-US'><Message>Error: 50000 Severity: 16 State: 1 boom</Message></RenderingInfo></Event>`
	p, _ := NewParser(rsrc("ec2:win", FormatWindowsXML, "mssql"))
	rs, ok := p.Parse(Record{Key: "x", Text: ev})
	w := rs[0].(*LogRow)
	if !ok || w.Level != "error" || w.Code != "17063" || w.Component != "MSSQLSERVER" || w.Attrs["channel"] != "Application" ||
		!strings.Contains(w.Message, "boom") || w.TS.Second() != 2 {
		t.Errorf("windows = %+v", w)
	}
}

// TestDMSTask: AWS DMS task log lines (synthesized in the documented shape): the time, component,
// level letter, an error code in brackets and the source location; a line in another shape is
// kept whole.
func TestDMSTask(t *testing.T) {
	in := "2026-12-30T01:02:03 [TASK_MANAGER    ]I:  Task 'ABCDEF' running full load and CDC in fresh start mode  (replicationtask.c:1234)\n" +
		"2026-12-30T01:02:04:123456 [SOURCE_CAPTURE  ]E:  Read next binary log event failed; mariadb_rpl_fetch error 1236 [1020403]  (mysql_endpoint_capture.c:3029)\n" +
		"2026-12-30T01:02:05 [TARGET_APPLY    ]W:  Some changes from the source database had no impact when applied to the target database.\n" +
		"2026-12-30T01:02:06 [SORTER          ]T:  trace line\n" +
		"not a dms line\n"
	rows, failed := parseText(t, in, rsrc("cw:dms", FormatDMSTask, ""))
	if len(rows) != 4 || failed != 0 {
		// the last line has no start of its own: it continues the trace record
		t.Fatalf("rows %d failed %d: %+v", len(rows), failed, rows)
	}
	a := rows[0].(*LogRow)
	if a.Level != "info" || a.Component != "TASK_MANAGER" || a.Attrs["at"] != "replicationtask.c:1234" ||
		a.Message != "Task 'ABCDEF' running full load and CDC in fresh start mode" || !a.TS.Equal(time.Date(2026, 12, 30, 1, 2, 3, 0, time.UTC)) {
		t.Errorf("info row %+v", a)
	}
	e := rows[1].(*LogRow)
	if e.Level != "error" || e.Code != "1020403" || e.Component != "SOURCE_CAPTURE" || e.TS.Nanosecond() != 123456000 ||
		!strings.HasSuffix(e.Message, "error 1236") {
		t.Errorf("error row %+v", e)
	}
	if w := rows[2].(*LogRow); w.Level != "warning" || w.Attrs["at"] != "" || !strings.HasSuffix(w.Message, "target database.") {
		t.Errorf("warning row %+v", w)
	}
	if d := rows[3].(*LogRow); d.Level != "debug" || !strings.HasSuffix(d.Message, "not a dms line") {
		t.Errorf("trace row %+v", d)
	}
	p, _ := NewParser(rsrc("cw:dms", FormatDMSTask, ""))
	rs, ok := p.Parse(Record{Key: "k", Text: "garbage"})
	if ok || rs[0].(*LogRow).Attrs["parse"] != "failed" {
		t.Errorf("garbage %+v", rs)
	}
	// a thread id in front
	rs, ok = p.Parse(Record{Key: "k", Text: "00012345: 2026-12-30T01:02:07 [IO              ]D:  x"})
	if !ok || rs[0].(*LogRow).Level != "debug" || rs[0].(*LogRow).Component != "IO" {
		t.Errorf("thread id %+v", rs)
	}
}

// TestRDSCloudWatch reads the synthesized CloudWatch events with the local parsers (3.4.2).
func TestRDSCloudWatch(t *testing.T) {
	type ev struct {
		Stream  string `json:"logStreamName"`
		Message string `json:"message"`
		ID      string `json:"eventId"`
	}
	for _, c := range []struct {
		file, format string
		table        string
		min          int
	}{
		{"synth-rds-mysql/error.json", FormatMySQLError, TableLogs, 2},
		{"synth-rds-mysql/slowquery.json", FormatMySQLSlow, TableSlow, 2},
		{"synth-rds-mysql/audit.json", FormatMySQLAudit, TableQuery, 2},
		{"synth-aurora-mysql/audit.json", FormatMySQLAudit, TableQuery, 3},
	} {
		var d struct{ Events []ev }
		if err := json.Unmarshal(readTestdata(t, c.file), &d); err != nil {
			t.Fatal(err)
		}
		p, _ := NewParser(rsrc("rds:x", c.format, "mysql"))
		n := 0
		for _, e := range d.Events {
			rs, ok := p.Parse(Record{Key: e.ID, Text: e.Message})
			if !ok {
				t.Errorf("%s: failed %q", c.file, e.Message)
			}
			n += len(byTable(rs)[c.table])
		}
		if n < c.min {
			t.Errorf("%s: %d rows in %s", c.file, n, c.table)
		}
	}
}

func TestDecodeText(t *testing.T) {
	if DecodeText([]byte("\xEF\xBB\xBFabc"), "") != "abc" || DecodeText([]byte{'a', 0, 'b', 0}, "utf-16le") != "ab" ||
		DecodeText([]byte{0xFE, 0xFF, 0, 'x'}, "") != "x" || DecodeText([]byte("a\xffb"), "") != "a\uFFFDb" {
		t.Error("DecodeText")
	}
}

func TestPostgreSQLPrefix(t *testing.T) {
	s := rsrc("ec2:pg", FormatPostgreSQL, "postgresql")
	s.PGPrefix = "%m [%p] %q%u@%d "
	rows, failed := parseText(t, "2026-12-23 04:00:00.123 KST [77] app@shop LOG:  duration: 10.5 ms  statement: select 1\n2026-12-23 04:00:01.000 KST [78] LOG:  checkpoint starting: time\n", s)
	if failed != 0 || len(rows) != 2 {
		t.Fatalf("rows = %+v failed %d", rows, failed)
	}
	sl := rows[0].(*SlowRow)
	if sl.User != "app" || sl.DB != "shop" || sl.DurationMS != 10.5 {
		t.Errorf("slow = %+v", sl)
	}
	// KST is +09:00 whatever the agent's zone (Go reads an unknown abbreviation as offset 0)
	if want := time.Date(2026, 12, 22, 19, 0, 0, 123e6, time.UTC); !sl.Meta.TS.Equal(want) {
		t.Errorf("ts = %v, want %v", sl.Meta.TS.UTC(), want)
	}
	seoul, _ := time.LoadLocation("Asia/Seoul")
	for _, c := range []struct {
		in  string
		loc *time.Location
		out time.Time
	}{
		{"2026-12-25 16:30:12 KST", time.UTC, time.Date(2026, 12, 25, 7, 30, 12, 0, time.UTC)},
		{"2026-12-25 16:30:12 KST", seoul, time.Date(2026, 12, 25, 7, 30, 12, 0, time.UTC)},
		{"2026-12-25 07:30:12 UTC", seoul, time.Date(2026, 12, 25, 7, 30, 12, 0, time.UTC)},
		{"2026-07-01 09:00:00 PDT", time.UTC, time.Date(2026, 7, 1, 16, 0, 0, 0, time.UTC)},
		{"2026-12-25 16:30:12", seoul, time.Date(2026, 12, 25, 7, 30, 12, 0, time.UTC)},
	} {
		if got, ok := pgTime(c.in, c.loc); !ok || !got.Equal(c.out) {
			t.Errorf("pgTime(%q, %v) = %v %v, want %v", c.in, c.loc, got.UTC(), ok, c.out)
		}
	}
	if _, err := NewParser(Source{Format: FormatPostgreSQL, PGPrefix: "%t:%r:%u@%d:[%p]:"}); err != nil {
		t.Fatal(err)
	}
}
