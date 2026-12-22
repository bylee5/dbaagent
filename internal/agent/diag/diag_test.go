package diag

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

func strp(s string) *string { return &s }

func TestCheckerDeltaAndCycles(t *testing.T) {
	trig := []api.DiagTrigger{{Name: "threads", Source: api.DiagSourceStatus, Var: "Threads_running", Op: ">", Value: 10, Cycles: 2},
		{Name: "qps", Source: api.DiagSourceStatus, Var: "Questions", Op: ">", Value: 100, Delta: true, Cycles: 1}}
	c := NewChecker()
	t0 := time.Unix(1000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	if f, _ := c.Observe(at(0), trig, map[string]float64{"threads": 20, "qps": 1000}); f != "" {
		t.Fatalf("fired on the first check: %s", f) // threads 1 cycle; qps has no previous value
	}
	f, v := c.Observe(at(1), trig, map[string]float64{"threads": 20, "qps": 1050})
	if f != "threads" || v["qps"] != 50 {
		t.Fatalf("fired %q vals %v", f, v)
	}
	// counts reset on fire; a counter going down (restart) is no value
	if f, _ := c.Observe(at(2), trig, map[string]float64{"threads": 20, "qps": 10}); f != "" {
		t.Fatalf("fired after reset: %s", f)
	}
	if f, _ := c.Observe(at(4), trig, map[string]float64{"threads": 1, "qps": 410}); f != "qps" {
		t.Fatalf("qps 200/s did not fire: %q", f)
	}
	h := string(c.History("qps", trig, time.UTC))
	if !strings.Contains(h, "qps") || !strings.Contains(h, "Questions") {
		t.Fatalf("history:\n%s", h)
	}
}

// fakeConn writes small engine files in the pt-stalk layout.
type fakeConn struct {
	mu     sync.Mutex
	vals   map[string]float64
	ticks  int
	closed bool
	big    int // bytes of random data per tick in "big"
}

func (f *fakeConn) Values(context.Context, []api.DiagTrigger) (map[string]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vals, nil
}
func (f *fakeConn) Start(_ context.Context, w *Writer, at time.Time) {
	w.Append("variables", []byte("x\t1\n"))
}
func (f *fakeConn) Tick(_ context.Context, w *Writer, at time.Time) {
	f.mu.Lock()
	f.ticks++
	f.mu.Unlock()
	w.Page("mysqladmin", at, StatusTable([]string{"Questions", "Threads_running"}, map[string]string{"Questions": "5", "Threads_running": "2"}))
	if f.big > 0 {
		b := make([]byte, f.big)
		rand.Read(b)
		w.Append("big", b)
	}
}
func (f *fakeConn) End(context.Context, *Writer, time.Time) {}
func (f *fakeConn) Close()                                  { f.mu.Lock(); f.closed = true; f.mu.Unlock() }

func fakeProc(t *testing.T) string {
	dir := t.TempDir()
	write := func(p, s string) {
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("stat", "cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 100 0 100 800 0 0 0 0 0 0\n")
	write("meminfo", "MemTotal: 1000 kB\n")
	write("loadavg", "0.10 0.20 0.30 1/100 42\n")
	write("net/dev", "Inter-| Receive\n")
	write("42/stat", "42 (mysqld) S 1 42 42 0 -1 0 0 0 0 0 150 50 0 0 20 0 30 0 100 1000 2048 0 0\n")
	write("42/comm", "mysqld\n")
	write("42/cmdline", "/usr/sbin/mysqld\x00--defaults-file=/etc/my.cnf\x00")
	if err := os.MkdirAll(filepath.Join(dir, "42", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testCapturer(t *testing.T) (*Capturer, *[]api.DiagCapture, *[]string) {
	var mu sync.Mutex
	var reports []api.DiagCapture
	var results []string
	c := &Capturer{StateDir: t.TempDir(), OS: OS{Proc: fakeProc(t), Look: func(string) (string, error) { return "", os.ErrNotExist }},
		Report: func(d api.DiagCapture) { mu.Lock(); reports = append(reports, d); mu.Unlock() },
		Done:   func(_, _, r string, _ time.Time) { mu.Lock(); results = append(results, r); mu.Unlock() },
		Free:   func(string) (uint64, uint64, error) { return 10 << 30, 20 << 30, nil },
		Loc:    time.UTC, Tick: 20 * time.Millisecond}
	return c, &reports, &results
}

func engineOf(conn Conn) *Engine {
	return &Engine{Name: api.EngineMySQL, Process: "mysqld", Ready: func() bool { return true },
		Connect: func(context.Context) (Conn, error) { return conn, nil }}
}

func readBundle(t *testing.T, data []byte) map[string][]byte {
	files := map[string][]byte{}
	err := parse.ReadBundle(bytes.NewReader(data), parse.DefaultLimits, func(name string, _ int64, r io.Reader) error {
		if !parse.ValidName(name) {
			t.Errorf("bad name %q", name)
		}
		b, err := io.ReadAll(r)
		files[name] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func kindOf(t *testing.T, files map[string][]byte, kind string) []byte {
	for n, b := range files {
		if _, k, ok := parse.SplitName(n); ok && k == kind {
			return b
		}
	}
	t.Fatalf("no %s file in %v", kind, keys(files))
	return nil
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestCaptureBundle(t *testing.T) {
	c, reports, results := testCapturer(t)
	conn := &fakeConn{}
	d, err := c.Capture(context.Background(), Request{Engine: engineOf(conn), Trigger: "threads",
		Values: map[string]float64{"threads": 30}, RunTime: 300 * time.Millisecond, Options: api.DiagOptions{Lsof: true}})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != api.DiagOK || len(*reports) != 1 || (*results)[0] != "ok" || !conn.closed {
		t.Fatalf("status %s reports %d results %v closed %v", d.Status, len(*reports), *results, conn.closed)
	}
	if d.Size != int64(len(d.Data)) || len(d.SHA256) != 64 || conn.ticks < 1 {
		t.Fatalf("size %d data %d sha %q ticks %d", d.Size, len(d.Data), d.SHA256, conn.ticks)
	}
	files := readBundle(t, d.Data)
	for _, k := range []string{"trigger-threads", "variables", "mysqladmin", "meminfo", "loadavg", "procstat", "ps", "lsof", "meta.json"} {
		kindOf(t, files, k)
	}
	if len(files) != len(d.Files) {
		t.Fatalf("bundle %d files, report %d", len(files), len(d.Files))
	}
	s, err := parse.Mysqladmin(bytes.NewReader(kindOf(t, files, "mysqladmin")))
	if err != nil || len(s.Times) != conn.ticks || s.Get("Questions")[0] != 5 {
		t.Fatalf("mysqladmin round trip: %v %+v", err, s)
	}
	if !strings.Contains(string(kindOf(t, files, "ps")), "/usr/sbin/mysqld --defaults-file=/etc/my.cnf") {
		t.Fatalf("ps:\n%s", kindOf(t, files, "ps"))
	}
	var m meta
	if err := json.Unmarshal(kindOf(t, files, "meta.json"), &m); err != nil || m.ID != d.ID || m.Values["threads"] != 30 {
		t.Fatalf("meta %v %+v", err, m)
	}
	if ents, _ := os.ReadDir(filepath.Join(c.StateDir, "diag", "work")); len(ents) != 0 {
		t.Fatalf("work dir left: %v", ents)
	}
}

func TestCaptureDropsLargestToFit(t *testing.T) {
	c, _, _ := testCapturer(t)
	c.MaxBundle = 64 << 10
	d, err := c.Capture(context.Background(), Request{Engine: engineOf(&fakeConn{big: 70 << 10}), Trigger: "manual", RunTime: 60 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != api.DiagOK || len(d.Dropped) != 1 || !strings.HasSuffix(d.Dropped[0], "-big") || d.Size > c.MaxBundle {
		t.Fatalf("status %s dropped %v size %d", d.Status, d.Dropped, d.Size)
	}
	files := readBundle(t, d.Data)
	if _, ok := files[d.Dropped[0]]; ok {
		t.Fatal("dropped file is in the bundle")
	}
}

func TestCaptureSizeStop(t *testing.T) {
	c, _, _ := testCapturer(t)
	c.MaxRaw = 50 << 10
	d, err := c.Capture(context.Background(), Request{Engine: engineOf(&fakeConn{big: 20 << 10}), Trigger: "manual", RunTime: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if d.Stopped != StoppedSize || d.FinishedAt.Sub(d.StartedAt) > 5*time.Second {
		t.Fatalf("stopped %q took %v", d.Stopped, d.FinishedAt.Sub(d.StartedAt))
	}
}

func TestCaptureDiskAndBusy(t *testing.T) {
	c, _, results := testCapturer(t)
	c.Free = func(string) (uint64, uint64, error) { return 5 << 30, 100 << 30, nil } // under 10 percent
	if _, err := c.Capture(context.Background(), Request{Engine: engineOf(&fakeConn{}), Trigger: "manual", RunTime: time.Millisecond}); err != ErrDisk {
		t.Fatalf("err %v", err)
	}
	if (*results)[0] != "skipped_disk" {
		t.Fatalf("results %v", *results)
	}
	c.Free = nil
	c.init()
	c.sem <- struct{}{}
	if _, err := c.TryCapture(context.Background(), Request{Engine: engineOf(&fakeConn{}), Trigger: "x", RunTime: time.Millisecond}); err != ErrBusy {
		t.Fatalf("err %v", err)
	}
}

func TestWatcherFiresAndHolds(t *testing.T) {
	c, reports, results := testCapturer(t)
	conn := &fakeConn{vals: map[string]float64{"threads": 50}}
	pol := &Policy{Default: api.DiagPolicy{Engine: api.EngineMySQL, Enabled: true, IntervalSec: 1, RunTimeSec: 0, CooldownSec: 300, MaxPerHour: 4,
		Triggers: []api.DiagTrigger{{Name: "threads", Source: api.DiagSourceStatus, Var: "Threads_running", Op: ">", Value: 10, Cycles: 1}}},
		File: filepath.Join(t.TempDir(), "p.json")}
	var up []bool
	w := &Watcher{Engine: engineOf(conn), Policy: pol, Cap: c, Up: func(_ string, on, u bool) { up = append(up, on && u) }}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	w.Run(ctx)
	if len(*reports) != 1 || (*reports)[0].Trigger != "threads" {
		t.Fatalf("reports %d", len(*reports))
	}
	held := 0
	for _, r := range *results {
		if r == "skipped_limit" {
			held++
		}
	}
	if held == 0 || !up[0] {
		t.Fatalf("results %v up %v", *results, up)
	}
}

func TestPolicyKeepsLastGood(t *testing.T) {
	file := filepath.Join(t.TempDir(), "p.json")
	good := api.DefaultDiagPolicy(api.Env("dev"), "h", api.EngineMySQL)
	good.Enabled = true
	p := &Policy{Default: api.DefaultDiagPolicy(api.Env("dev"), "h", api.EngineMySQL), File: file,
		Fetch: func(context.Context) (api.DiagPolicy, error) { return good, nil }}
	p.update(context.Background())
	if !p.Get().Enabled {
		t.Fatal("not updated")
	}
	bad := good
	bad.IntervalSec = 0
	p.Fetch = func(context.Context) (api.DiagPolicy, error) { return bad, nil }
	p.update(context.Background())
	if p.Get().IntervalSec != good.IntervalSec {
		t.Fatal("invalid policy taken")
	}
	q := &Policy{Default: api.DefaultDiagPolicy(api.Env("dev"), "h", api.EngineMySQL), File: file}
	if !q.Get().Enabled {
		t.Fatal("not loaded from disk")
	}
}

func TestMongoLookupAndMask(t *testing.T) {
	doc := bson.D{{Key: "connections", Value: bson.D{{Key: "current", Value: int32(12)}}},
		{Key: "wiredTiger", Value: bson.D{{Key: "cache", Value: bson.D{{Key: "bytes currently in the cache", Value: int64(5 << 20)}}}}},
		{Key: "a.b", Value: 2.5}}
	for path, want := range map[string]float64{"connections.current": 12, "wiredTiger.cache.bytes currently in the cache": 5 << 20, "a.b": 2.5} {
		if v, ok := lookup(doc, path); !ok || v != want {
			t.Errorf("%s = %v %v", path, v, ok)
		}
	}
	if _, ok := lookup(doc, "connections.nope"); ok {
		t.Error("missing path found")
	}
	m := maskDoc(bson.D{{Key: "argv", Value: bson.A{"mongod", "--sslPEMKeyPassword", "s1", "--ldapQueryPassword=s2", "--port", "27017"}},
		{Key: "parsed", Value: bson.D{{Key: "security", Value: bson.D{{Key: "keyFile", Value: "/k"}, {Key: "ldapQueryPassword", Value: "s3"}}}}}})
	b, err := ejson(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"s1", "s2", "s3"} {
		if strings.Contains(string(b), `"`+s+`"`) {
			t.Fatalf("secret %s left: %s", s, b)
		}
	}
	if !strings.Contains(string(b), "27017") || !strings.Contains(string(b), "/k") {
		t.Fatalf("too much masked: %s", b)
	}
}

func TestEJSONRoundTrip(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(dir, "2026_12_22_01_02_03", 1<<20, time.UTC)
	at := time.Unix(1797894239, 0)
	for i := 0; i < 3; i++ {
		b, _ := ejson(bson.D{{Key: "connections", Value: bson.D{{Key: "current", Value: int32(10 + i)}}}, {Key: "localTime", Value: bson.DateTime(at.UnixMilli())}})
		w.Page("serverstatus", at.Add(time.Duration(i)*time.Second), b)
		ops, _ := ejson(bson.D{{Key: "opid", Value: int64(7)}, {Key: "secs_running", Value: int64(i)}, {Key: "ns", Value: "a.b"}, {Key: "active", Value: true}})
		w.Page("currentop", at.Add(time.Duration(i)*time.Second), append(append([]byte("["), ops...), ']'))
	}
	f, _ := os.Open(filepath.Join(dir, "2026_12_22_01_02_03-serverstatus"))
	defer f.Close()
	s, err := parse.ServerStatusSeries(f)
	if err != nil || len(s.Times) != 3 || s.Get("connections.current")[2] != 12 {
		t.Fatalf("%v %+v", err, s)
	}
	g, _ := os.Open(filepath.Join(dir, "2026_12_22_01_02_03-currentop"))
	defer g.Close()
	pages, err := parse.CurrentOps(g)
	if err != nil || len(pages) != 3 || len(pages[2].Ops) != 1 || pages[2].Ops[0].NS != "a.b" {
		t.Fatalf("%v %+v", err, pages)
	}
}

func TestVerticalRoundTrip(t *testing.T) {
	cols := []string{"Id", "User", "Info"}
	rows := [][]*string{{strp("1"), strp("root"), nil}, {strp("22"), strp("app"), strp("select 1")}}
	got := parse.Vertical(strings.Split(strings.TrimSuffix(string(Vertical(cols, rows)), "\n"), "\n"))
	if len(got) != 2 || got[1].Get("Info") != "select 1" || got[0].Get("User") != "root" {
		t.Fatalf("%+v", got)
	}
}

func TestOSProcAndCPU(t *testing.T) {
	o := OS{Proc: fakeProc(t)}
	if o.pid("mysqld") != 42 || o.pid("mongod") != 0 {
		t.Fatal("pid lookup")
	}
	cpu := &CPU{Proc: o.Proc}
	if _, ok := cpu.Percent(); ok {
		t.Fatal("first reading has a value")
	}
	os.WriteFile(filepath.Join(o.Proc, "stat"), []byte("cpu  150 0 150 900 0 0 0 0 0 0\n"), 0o644)
	if v, ok := cpu.Percent(); !ok || v < 49 || v > 51 {
		t.Fatalf("cpu %v %v", v, ok)
	}
}
