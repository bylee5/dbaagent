package logparse

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// parseFile frames and parses a testdata file the way the agent's file reader does.
func parseFile(t *testing.T, path string, src Source) (rows []Row, failed int) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", path))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p, err := NewParser(src)
	if err != nil {
		t.Fatal(err)
	}
	fr := NewFramer(src.Format)
	emit := func(x Frame) {
		rs, ok := p.Parse(Record{Key: "1:2:" + strconv.FormatInt(x.Offset, 10), Text: x.Text, Truncated: x.Truncated,
			Time: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)})
		if !ok {
			failed++
			t.Logf("%s: parse failed at %d: %.120q", path, x.Offset, x.Text)
		}
		for _, r := range rs {
			Normalize(r) // as Batch.Add does
		}
		rows = append(rows, rs...)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), MaxRecord+1)
	var off int64
	for sc.Scan() {
		line := sc.Text()
		if x, ok := fr.Push(strings.TrimSuffix(line, "\r"), off); ok {
			emit(x)
		}
		off += int64(len(line)) + 1
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if x, ok := fr.Flush(); ok {
		emit(x)
	}
	return rows, failed
}

func src(name string) Source {
	return Source{Env: "dev", Host: "db1", Engine: "mysql", Name: name, Format: FormatOf(name), Managed: true}
}

func byTable(rows []Row) map[string][]Row {
	m := map[string][]Row{}
	for _, r := range rows {
		m[r.Table()] = append(m[r.Table()], r)
	}
	return m
}

// checkIDs fails when two rows of one table share a row_id or a row has no time.
func checkIDs(t *testing.T, rows []Row) {
	t.Helper()
	seen := map[string]bool{}
	for _, r := range rows {
		k := r.Table() + strconv.FormatUint(r.Base().RowID, 10)
		if seen[k] {
			t.Errorf("duplicate row_id in %s: %+v", r.Table(), r)
		}
		seen[k] = true
		if r.Base().TS.IsZero() {
			t.Errorf("row without time: %+v", r)
		}
	}
}

func TestMySQLError(t *testing.T) {
	for _, dir := range []string{"mysql97", "mysql2610"} {
		rows, failed := parseFile(t, dir+"/error.log", src("mysql_error"))
		if failed != 0 {
			t.Errorf("%s: %d records failed", dir, failed)
		}
		checkIDs(t, rows)
		tb := byTable(rows)
		if len(tb[TableLogs]) < 500 {
			t.Errorf("%s: %d log rows", dir, len(tb[TableLogs]))
		}
		levels := map[string]int{}
		for _, r := range tb[TableLogs] {
			l := r.(*LogRow)
			levels[l.Level]++
			if l.Code != "" && !strings.HasPrefix(l.Code, "MY-") {
				t.Errorf("code %q", l.Code)
			}
		}
		if levels["info"] == 0 || levels["warning"] == 0 {
			t.Errorf("%s: levels %v", dir, levels)
		}
		denied := tb[TableQuery]
		if len(denied) == 0 {
			t.Fatalf("%s: no FAILED_CONNECT from MY-010926", dir)
		}
		for _, r := range denied {
			q := r.(*QueryRow)
			if q.Op != OpFailedConnect || q.User == "" || q.Client == "" || q.Retcode != 1045 {
				t.Errorf("%s: bad failed connect %+v", dir, q)
			}
		}
	}
}

func TestMySQLSlow(t *testing.T) {
	for _, dir := range []string{"mysql97", "mysql2610"} {
		rows, failed := parseFile(t, dir+"/slowquery.log", src("mysql_slow"))
		if failed != 0 {
			t.Errorf("%s: %d failed", dir, failed)
		}
		checkIDs(t, rows)
		if len(rows) < 20 {
			t.Fatalf("%s: %d slow rows", dir, len(rows))
		}
		for _, r := range rows {
			s := r.(*SlowRow)
			if s.DurationMS <= 0 || s.User == "" || s.Query == "" || s.Fingerprint == "" || len(s.Digest) != 32 || s.NormVer != NormVersion {
				t.Errorf("%s: incomplete slow row %+v", dir, s)
			}
			if strings.Contains(s.Query, "SET timestamp") {
				t.Errorf("SET timestamp kept: %q", s.Query)
			}
		}
	}
	rows, _ := parseFile(t, "mysql97/slowquery.log", src("mysql_slow"))
	s := rows[0].(*SlowRow)
	if s.User != "dba_agent" || s.Client != "localhost" || s.DurationMS < 35000 || s.Op != "select" ||
		s.TS.Format(time.RFC3339Nano) != "2026-12-21T23:01:41.604097Z" {
		t.Errorf("first slow row %+v", s)
	}
	if s.Fingerprint != "select sleep(?)" || s.Digest != Digest("select sleep(?)") {
		t.Errorf("fp %q %q", s.Fingerprint, s.Digest)
	}
}

func TestMySQLGeneral(t *testing.T) {
	rows, failed := parseFile(t, "mysql97/general.log", src("mysql_general"))
	if failed != 0 {
		t.Errorf("%d failed", failed)
	}
	checkIDs(t, rows)
	var denied, withUser int
	for _, r := range rows {
		q := r.(*QueryRow)
		if q.Kind != KindGeneral {
			t.Errorf("kind %q", q.Kind)
		}
		if q.Retcode == 1045 {
			denied++
		}
		if q.Op == "Query" && q.User != "" {
			withUser++
		}
		if strings.Contains(q.Query, "Sample#pw") {
			t.Errorf("password in general row: %q", q.Query)
		}
	}
	if denied != 4 || withUser < 10 {
		t.Errorf("denied %d, queries with user %d", denied, withUser)
	}
}

func TestMySQLAudit(t *testing.T) {
	rows, failed := parseFile(t, "mysql97/audit.log", src("mysql_audit"))
	if failed != 0 {
		t.Errorf("%d failed", failed)
	}
	checkIDs(t, rows)
	ops := map[string]int{}
	for _, r := range rows {
		q := r.(*QueryRow)
		ops[q.Op]++
		if q.Op == "QUERY" && q.Query == "" {
			t.Errorf("query row without query %+v", q)
		}
	}
	if ops[OpFailedConnect] != 4 || ops["CONNECT"] == 0 || ops["QUERY"] < 10 {
		t.Errorf("ops %v", ops)
	}
	for _, r := range rows {
		q := r.(*QueryRow)
		if strings.HasPrefix(q.Query, "GRANT SELECT") && q.Query != "GRANT SELECT ON `la_sample`.* TO 'la_sample_u'@'%'" {
			t.Errorf("unescape: %q", q.Query)
		}
	}
}

func TestMongod(t *testing.T) {
	for _, dir := range []string{"mongo83", "mongo90"} {
		s := src("mongod")
		s.Engine = "mongodb"
		rows, failed := parseFile(t, dir+"/mongod.log", s)
		if failed != 0 {
			t.Errorf("%s: %d failed", dir, failed)
		}
		checkIDs(t, rows)
		tb := byTable(rows)
		if len(tb[TableSlow]) < 10 {
			t.Errorf("%s: %d slow rows", dir, len(tb[TableSlow]))
		}
		for _, r := range tb[TableSlow] {
			x := r.(*SlowRow)
			// a command mongod did not know has no ns and no command
			if x.Op == "" || x.Query != "" && (x.NS == "" || x.Fingerprint == "" || x.Digest == "") {
				t.Errorf("%s: slow %+v", dir, x)
			}
		}
		lv := map[string]int{}
		for _, r := range tb[TableLogs] {
			lv[r.(*LogRow).Level]++
		}
		if lv["info"] == 0 {
			t.Errorf("%s: levels %v", dir, lv)
		}
	}
	s := src("mongod")
	rows, _ := parseFile(t, "mongo90/authfail.log", s)
	var fails []*QueryRow
	for _, r := range rows {
		if q, ok := r.(*QueryRow); ok {
			fails = append(fails, q)
		}
	}
	if len(fails) != 2 || fails[0].User != "la_sample_bad" || fails[0].Client != "127.0.0.1:49852" ||
		fails[0].Retcode != 11 || fails[0].ConnID != 121 || fails[0].DB != "admin" {
		t.Errorf("auth fails %+v", fails)
	}
}

func TestJournal(t *testing.T) {
	sys := src("journal:system")
	rows, failed := parseFile(t, "journal/journal.json", sys)
	if failed != 0 {
		t.Errorf("%d failed", failed)
	}
	checkIDs(t, rows)
	all, _ := parseFile(t, "journal/journal.json", src("journal:dba-agent"))
	if len(all) != 300 || len(rows) >= len(all) {
		t.Errorf("system kept %d of %d", len(rows), len(all))
	}
	for _, r := range rows {
		l := r.(*LogRow)
		p, _ := strconv.Atoi(l.Attrs["priority"])
		if p > 4 && l.Attrs["transport"] != "kernel" && l.Component != "systemd" {
			t.Errorf("kept %+v", l)
		}
	}
}

func TestRowsMarshal(t *testing.T) {
	rows, _ := parseFile(t, "mysql97/slowquery.log", src("mysql_slow"))
	b, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["ts"] != "2026-12-21 23:01:41.604097" || m["source"] != "mysql_slow" || m["env"] != "dev" {
		t.Errorf("json %s", b)
	}
}

func TestFingerprint(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT * FROM t WHERE id = 1":                    "select * from t where id = ?",
		"INSERT INTO t VALUES (1,'a'),(2,'b');":           "insert into t values(?+)",
		"  select sleep(2) ;\n":                           "select sleep(?)",
		"UPDATE  la_sample.t1\n SET v=\"c\"   WHERE id=1": "update la_sample.t? set v=? where id=?",
		"": "",
	} {
		if got := Fingerprint(in); got != want {
			t.Errorf("Fingerprint(%q) = %q, want %q", in, got, want)
		}
	}
	a := MongoFingerprint(json.RawMessage(`{"find":"c","filter":{"a":1,"b":{"$in":[1,2]}},"lsid":{"id":"x"},"$db":"d"}`))
	b := MongoFingerprint(json.RawMessage(`{"find":"c","filter":{"b":{"$in":[7]},"a":9},"$db":"d"}`))
	if a != b || b != "find c {filter: {a: ?, b: {$in: [?]}}}" {
		t.Errorf("mongo fp %q", b)
	}
	// pt-query-digest 3.7.2 printed ID 0xBDE465C77EDED11314F15BCC7A491124 for this class
	if d := Digest("select a from t where id=?"); d != "BDE465C77EDED11314F15BCC7A491124" {
		t.Errorf("digest %s", d)
	}
}

func TestFramerSlowAndCap(t *testing.T) {
	f := NewFramer(FormatMySQLSlow)
	var got []Frame
	for i, l := range []string{"# Time: x", "# User@Host: a[a] @ h []", "q1;", "# User@Host: b[b] @ h []", "q2;"} {
		if fr, ok := f.Push(l, int64(i)); ok {
			got = append(got, fr)
		}
	}
	if fr, ok := f.Flush(); ok {
		got = append(got, fr)
	}
	if len(got) != 2 || got[1].Offset != 3 {
		t.Fatalf("frames %+v", got)
	}
	f = NewFramer(FormatMySQLError)
	f.Push("2026-12-23T00:00:00Z 0 [Note] x", 0)
	long := strings.Repeat("y", MaxLine)
	for i := 0; i < 20; i++ {
		f.Push(long, 0)
	}
	fr, _ := f.Flush()
	if !fr.Truncated || len(fr.Text) > MaxRecord {
		t.Errorf("cap: truncated=%v len=%d", fr.Truncated, len(fr.Text))
	}
}

func TestClip(t *testing.T) {
	s, cut := Clip("가나다", 4)
	if s != "가" || !cut {
		t.Errorf("Clip = %q %v", s, cut)
	}
}

func TestWindowsLogonFailure(t *testing.T) {
	x := `<Event xmlns="http://schemas.microsoft.com/win/2004/08/events/event"><System><Provider Name="Microsoft-Windows-Security-Auditing"/><EventID>4625</EventID><Level>0</Level><TimeCreated SystemTime="2026-12-24T01:02:03.4567890Z"/><EventRecordID>991</EventRecordID><Channel>Security</Channel><Computer>WIN1</Computer></System><EventData><Data Name="TargetUserName">sa</Data><Data Name="TargetDomainName">WIN1</Data><Data Name="Status">0xc000006d</Data><Data Name="SubStatus">0xc000006a</Data><Data Name="LogonType">3</Data><Data Name="LogonProcessName">NtLmSsp</Data><Data Name="IpAddress">10.1.2.3</Data></EventData></Event>`
	p, err := NewParser(Source{Env: "prod", Host: "win1", Engine: "os", Name: SourceEventLog, Format: FormatOf(SourceEventLog), Managed: true})
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := p.Parse(Record{Key: "k", Text: x})
	if !ok || len(rows) != 2 {
		t.Fatalf("rows %d ok %v", len(rows), ok)
	}
	q, isQ := rows[1].(*QueryRow)
	if !isQ || q.Op != OpFailedConnect || q.User != `WIN1\sa` || q.Client != "10.1.2.3" || q.Retcode != 4625 {
		t.Fatalf("query row %+v", rows[1])
	}
	if l := rows[0].(*LogRow); l.Code != "4625" || l.Base().TS.Year() != 2026 {
		t.Fatalf("log row %+v", l)
	}
}

func TestMSSQLSlowParse(t *testing.T) {
	p, _ := NewParser(Source{Env: "prod", Host: "win1", Engine: "mssql", Name: "mssql_slow", Format: FormatMSSQLSlow, Managed: true})
	rows, ok := p.Parse(Record{Key: "f:1:0", Text: `{"ts":"2026-12-24T01:02:03Z","event":"sql_batch_completed","duration_us":1500000,"cpu_us":20000,"logical_reads":42,"row_count":3,"user":"app","client":"web1","db":"shop","statement":"SELECT * FROM [dbo].[t] WHERE id = 7"}`})
	if !ok || len(rows) != 1 {
		t.Fatalf("%d %v", len(rows), ok)
	}
	r := rows[0].(*SlowRow)
	if r.DurationMS != 1500 || r.KeysExamined != 42 || r.RowsSent != 3 || r.DB != "shop" || r.User != "app" || r.Plan != "cpu_ms=20" {
		t.Fatalf("%+v", r)
	}
	Normalize(r)
	if r.Fingerprint == "" || r.Digest == "" {
		t.Fatalf("fingerprint %q", r.Fingerprint)
	}
}
