package parse

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseTS(t *testing.T) {
	got, ok := ParseTS("TS 1797894239.013615874 2026-12-21 23:03:59")
	if !ok || !got.Equal(time.Unix(1797894239, 13615874)) {
		t.Fatalf("got %v %v", got, ok)
	}
	if got, ok := ParseTS("TS 1797894239.5"); !ok || got.Nanosecond() != 500000000 {
		t.Fatalf("short fraction: %v", got)
	}
	for _, s := range []string{"", "TS", "TS abc", "Time: 7", "XTS 1"} {
		if _, ok := ParseTS(s); ok {
			t.Errorf("%q read as a TS line", s)
		}
	}
}

func TestSplitPages(t *testing.T) {
	in := "head\nTS 1.0 a\nx\ny\nTS 2.0 b\nTS 3.0 c\nz"
	pages, err := SplitPages(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 4 {
		t.Fatalf("pages = %d: %+v", len(pages), pages)
	}
	if !pages[0].TS.IsZero() || pages[0].Lines[0] != "head" {
		t.Errorf("first page = %+v", pages[0])
	}
	if len(pages[2].Lines) != 0 || pages[3].Lines[0] != "z" {
		t.Errorf("an empty page or the last page was lost: %+v", pages)
	}
	if p, _ := SplitPages(strings.NewReader("")); len(p) != 0 {
		t.Errorf("empty file = %+v", p)
	}
	if p, _ := SplitPages(strings.NewReader("a\r\nb\r\n")); len(p) != 1 || p[0].Lines[1] != "b" {
		t.Errorf("no TS / CRLF = %+v", p)
	}
	if p, _ := SplitPages(strings.NewReader("\n\nTS 1.0\nx")); len(p) != 1 {
		t.Errorf("blank lines before the first TS made a page: %+v", p)
	}
}

func TestLineTooLong(t *testing.T) {
	r := io.MultiReader(strings.NewReader("TS 1.0\n"), io.LimitReader(repeat('x'), MaxLine+10))
	if _, err := SplitPages(r); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("err = %v", err)
	}
}

type repeat byte

func (b repeat) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestVertical(t *testing.T) {
	lines := strings.Split(`*************************** 1. row ***************************
     Id: 1
   User: app
   Info: SELECT a
FROM t
 Time: 9
   Info: no
*************************** 2. row ***************************
     Id: 2
   User: app
   Info: NULL
 Extra: 1
*************************** 3. row ***************************
  Type: InnoDB
  Name:
Status:
Buffer: x
Status: y`, "\n")
	rows := Vertical(lines)
	if len(rows) != 3 {
		t.Fatalf("rows = %d", len(rows))
	}
	if got := rows[0].Get("Info"); got != "SELECT a\nFROM t\n Time: 9\n   Info: no" {
		t.Errorf("multi-line Info = %q", got)
	}
	if len(rows[1]) != 3 || rows[1].Get("Info") != "NULL\n Extra: 1" {
		t.Errorf("a name outside the first row's columns became a column: %v", rows[1])
	}
	// Row 3 has columns the first row lacks: after its first column they continue its value.
	if len(rows[2]) != 1 || rows[2][0].Name != "Type" || !strings.HasPrefix(rows[2][0].Value, "InnoDB\n  Name:") {
		t.Errorf("third row = %v", rows[2])
	}
	single := Vertical(lines[12:], ColumnsInnoDBStatus...)
	if len(single) != 1 || single[0].Get("Status") != "\nBuffer: x\nStatus: y" || single[0].Get("Name") != "" {
		t.Errorf("InnoDB status row = %#v", single)
	}
	// Without the column list the first row of a file takes any new name.
	if r := Vertical(lines[12:]); len(r[0]) != 4 {
		t.Errorf("unknown single row = %#v", r)
	}
	// Columns come in order: a middle multi-line value may not hold an earlier column's name.
	mid := Vertical(strings.Split("**** 1. row ****\n a: 1\n b: x\n a: y\n c: 3\n**** 2. row ****\n a: 2\n b: z\n c: 4", "\n"))
	if len(mid) != 2 || mid[0].Get("b") != "x\n a: y" || mid[0].Get("c") != "3" || mid[1].Get("c") != "4" {
		t.Errorf("ordered columns = %#v", mid)
	}
	if Vertical([]string{"no rows", "Id: 1"}) != nil {
		t.Error("lines before a row marker made a row")
	}
}

func TestMysqladmin(t *testing.T) {
	in := `+---------------+-------+
| Variable_name | Value |
+---------------+-------+
| Questions     | 10    |
| Rsa_key       | -----BEGIN
MIIB
-----END
 |
| Uptime        | 5     |
| Ssl_cipher    |       |
+---------------+-------+
TS 100.0 x
| Variable_name | Value |
| Questions     | 15    |
| Questions     | 22    |
| Threads_running | 3 |
`
	s, err := Mysqladmin(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Times) != 3 || !s.Times[0].IsZero() || s.Times[1].Unix() != 100 || !s.Times[2].IsZero() {
		t.Fatalf("times = %v", s.Times)
	}
	q := s.Get("Questions")
	if q[0] != 10 || q[1] != 15 || q[2] != 22 {
		t.Errorf("Questions = %v", q)
	}
	u := s.Get("Uptime")
	if u[0] != 5 || !math.IsNaN(u[1]) {
		t.Errorf("Uptime = %v", u)
	}
	tr := s.Get("Threads_running")
	if len(tr) != 3 || !math.IsNaN(tr[0]) || tr[2] != 3 {
		t.Errorf("a variable first seen later = %v", tr)
	}
	if s.Get("Rsa_key") != nil || s.Get("MIIB") != nil {
		t.Error("multi-line value read")
	}
	if !math.IsNaN(s.Get("Ssl_cipher")[0]) {
		t.Error("empty value read as a number")
	}
	d := Delta([]float64{1, 3, 2, math.NaN(), 5})
	if !math.IsNaN(d[0]) || d[1] != 2 || !math.IsNaN(d[2]) || !math.IsNaN(d[3]) || !math.IsNaN(d[4]) {
		t.Errorf("Delta = %v", d)
	}
}

func TestPresetResolve(t *testing.T) {
	p := Preset{"x", []string{"a|b", "c", "d|e"}}
	vars, missing := p.Resolve(func(v string) bool { return v == "b" || v == "c" || v == "a" })
	if strings.Join(vars, ",") != "a,c" || strings.Join(missing, ",") != "d|e" {
		t.Errorf("vars=%v missing=%v", vars, missing)
	}
}

func TestMutexDeltas(t *testing.T) {
	a := "Type\tName\tStatus\nInnoDB\tx\twaits=5\nInnoDB\ty\twaits=1\nInnoDB\ty\twaits=1\nbad line\n"
	b := "Type\tName\tStatus\nInnoDB\ty\twaits=10\nInnoDB\tz\twaits=3\nInnoDB\tx\twaits=5\n"
	md, err := MutexDeltas(strings.NewReader(a), strings.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	want := []MutexDelta{{"y", 2, 10, 8}, {"z", 0, 3, 3}, {"x", 5, 5, 0}}
	if len(md) != 3 || md[0] != want[0] || md[1] != want[1] || md[2] != want[2] {
		t.Errorf("got %v", md)
	}
}

func TestLsofForm(t *testing.T) {
	in := `COMMAND   PID  USER   FD   TYPE DEVICE SIZE/OFF   NODE NAME
mysqld  100 mysql  cwd    DIR  259,1     4096    2 /data/mysql
mysqld  100 mysql    3u   REG  259,1     1000    3 /data/mysql/ib_log (deleted)
mysqld  100 mysql    4u  IPv4  12345      0t0  TCP *:mysql (LISTEN)
mysqld  100 mysql    5r  FIFO    0,13     0t0  44 pipe
`
	s, err := Lsof(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if s.Total != 4 || s.Deleted != 1 || s.ByType[0] != (Count{"file", 2}) {
		t.Errorf("got %+v", s)
	}
	if len(s.ByDir) != 2 {
		t.Errorf("dirs = %v", s.ByDir)
	}
}

func TestGrep(t *testing.T) {
	in := "a\nb\nMATCH 1\nc\nd\ne\nf\nmatch 2\nmatch 3\ng\n"
	got, full, err := Grep(strings.NewReader(in), "match", 1, 100)
	if err != nil || full {
		t.Fatal(full, err)
	}
	var lines []string
	for _, g := range got {
		lines = append(lines, g.Text)
	}
	if strings.Join(lines, "|") != "b|MATCH 1|c|--|f|match 2|match 3|g" {
		t.Errorf("got %q", lines)
	}
	got, _, _ = Grep(strings.NewReader(in), "match", 0, 100)
	if len(got) != 4 || got[1].Text != "--" {
		t.Errorf("no context = %+v", got)
	}
	got, full, _ = Grep(strings.NewReader(in), "match", 1, 4)
	if !full || len(got) != 3 {
		t.Errorf("limit = %v %+v", full, got)
	}
	if got, _, _ := Grep(strings.NewReader(in), "", 1, 10); got != nil {
		t.Error("empty pattern matched")
	}
	if got, _, _ := Grep(strings.NewReader("a.b\naxb\n"), "a.b", 0, 10); len(got) != 1 {
		t.Errorf("pattern was not a fixed string: %+v", got)
	}
}

func TestEJSON(t *testing.T) {
	in := `TS 10.0 a
{"a":{"b":1,"c":true,"d":{"$numberLong":"9007199254740993"}},"arr":[1,2],"t":{"$date":"2026-12-21T23:00:00Z"}}
TS 11.0 b
not json
TS 12.0 c
{"a":{"b":4},"x y":{"z":2}}
`
	pages, err := EJSONPages(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 || pages[1].Doc != nil || pages[2].Doc == nil {
		t.Fatalf("pages = %+v", pages)
	}
	s, err := ServerStatusSeries(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if b := s.Get("a.b"); len(b) != 3 || b[0] != 1 || !math.IsNaN(b[1]) || b[2] != 4 {
		t.Errorf("a.b = %v", b)
	}
	if s.Get("a.c")[0] != 1 || s.Get("a.d")[0] != 9007199254740992 || s.Get("x y.z")[2] != 2 {
		t.Errorf("series = %v", s.Values)
	}
	if s.Get("t")[0] != float64(time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC).Unix()) {
		t.Errorf("date = %v", s.Get("t"))
	}
	if s.Get("arr") != nil || s.Get("arr.0") != nil {
		t.Error("array read")
	}
}

func TestCurrentOps(t *testing.T) {
	in := `TS 10.0 a
[{"type":"op","desc":"conn1","opid":{"$numberLong":"77"},"active":true,"op":"command","ns":"admin.$cmd","secs_running":30,"command":{"hello":1,"maxAwaitTimeMS":10000}},
`
	in = strings.TrimSuffix(in, ",\n") + `,{"type":"op","desc":"conn2","opid":5,"op":"query","ns":"db.c","microsecs_running":2500000,"effectiveUsers":[{"user":"app","db":"admin"}],"waitingForLock":true,"command":{"find":"c","filter":{"k":"` + strings.Repeat("v", MaxCommand) + `"},"lsid":{"id":1},"$db":"db"}},{"type":"op","desc":"Checkpointer","op":"none","ns":""}]
`
	pages, err := CurrentOps(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	ops := pages[0].Ops
	if len(ops) != 3 || ops[0].Desc != "conn1" || ops[1].Desc != "conn2" {
		t.Fatalf("ops = %+v", ops)
	}
	if !ops[0].Background || ops[1].Background || !ops[2].Background {
		t.Errorf("background = %v %v %v", ops[0].Background, ops[1].Background, ops[2].Background)
	}
	o := ops[1]
	if o.Opid != "5" || o.Secs != 2.5 || o.User != "app@admin" || !o.WaitingForLock {
		t.Errorf("op = %+v", o)
	}
	if strings.Contains(o.Command, "lsid") || strings.Contains(o.Command, "$db") || len(o.Command) > MaxCommand+3 {
		t.Errorf("command = %d %q", len(o.Command), o.Command[:40])
	}
	if ops[0].Opid != "77" {
		t.Errorf("opid = %q", ops[0].Opid)
	}
}

// tarball builds a tar.gz from entries.
type entry struct {
	h    tar.Header
	body string
}

func tarball(t testing.TB, entries ...entry) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := e.h
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		h.Mode = 0o644
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func file(name, body string) entry { return entry{tar.Header{Name: name}, body} }

func readAll(b []byte, lim Limits) ([]string, error) {
	var names []string
	err := ReadBundle(bytes.NewReader(b), lim, func(n string, _ int64, r io.Reader) error {
		names = append(names, n)
		_, err := io.Copy(io.Discard, r)
		return err
	})
	return names, err
}

func TestReadBundle(t *testing.T) {
	const n1, n2 = "2026_12_21_23_03_57-processlist", "2026_12_21_23_03_57-meta.json"
	ok := tarball(t, entry{tar.Header{Name: "./", Typeflag: tar.TypeDir}, ""}, file("./"+n1, "x"), file(n2, "{}"))
	names, err := readAll(ok, DefaultLimits)
	if err != nil || strings.Join(names, ",") != n1+","+n2 {
		t.Fatalf("names=%v err=%v", names, err)
	}
	for name, b := range map[string][]byte{
		"slip":        tarball(t, file("../"+n1, "x")),
		"abs":         tarball(t, file("/tmp/"+n1, "x")),
		"subdir":      tarball(t, file("a/"+n1, "x")),
		"bad name":    tarball(t, file("processlist", "x")),
		"dotdot name": tarball(t, file("2026_12_21_23_03_57-..", "x")),
		"symlink":     tarball(t, entry{tar.Header{Name: n1, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, ""}),
		"hardlink":    tarball(t, entry{tar.Header{Name: n1, Typeflag: tar.TypeLink, Linkname: n2}, ""}),
		"dir":         tarball(t, entry{tar.Header{Name: "2026_12_21_23_03_57-d/", Typeflag: tar.TypeDir}, ""}),
		"twice":       tarball(t, file(n1, "x"), file("./"+n1, "y")),
		"not gzip":    []byte("plain"),
		"truncated":   ok[:len(ok)-30],
	} {
		if _, err := readAll(b, DefaultLimits); !errors.Is(err, ErrBundle) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	lim := Limits{MaxFiles: 1, MaxFile: 4, MaxTotal: 5}
	for name, b := range map[string][]byte{
		"files": tarball(t, file(n1, "x"), file(n2, "y")),
		"file":  tarball(t, file(n1, "12345")),
		"total": tarball(t, entry{tar.Header{Name: n1}, "1234"}, entry{tar.Header{Name: n2}, "12"}),
	} {
		l := lim
		if name == "total" {
			l.MaxFiles = 5
		}
		if _, err := readAll(b, l); !errors.Is(err, ErrBundle) {
			t.Errorf("limit %s: err = %v", name, err)
		}
	}
	// An error from fn stops the walk and comes back as it is.
	stop := errors.New("stop")
	err = ReadBundle(bytes.NewReader(ok), DefaultLimits, func(string, int64, io.Reader) error { return stop })
	if err != stop {
		t.Errorf("fn error = %v", err)
	}
}

func TestNames(t *testing.T) {
	p, k, ok := SplitName("2026_12_21_23_03_57-trigger-threads_running")
	if !ok || p != "2026_12_21_23_03_57" || k != "trigger-threads_running" {
		t.Errorf("%q %q %v", p, k, ok)
	}
	for _, n := range []string{"", "2026_12_21_23_03_57-", "2026_12_21_23_03_57-a/b", "2026_12_21_23_03_57-a b", "2026-12-21_23_03_57-x", "2026_12_21_23_03_57-a\x00", "2026_12_21_23_03_57-x..y"} {
		if ValidName(n) {
			t.Errorf("%q accepted", n)
		}
	}
	tm, err := PrefixTime("2026_12_21_23_03_57", time.UTC)
	if err != nil || tm != time.Date(2026, 12, 21, 23, 3, 57, 0, time.UTC) {
		t.Errorf("%v %v", tm, err)
	}
}
