package diag

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

// TestMongoCollector runs against a real mongod, e.g. on a lab host:
// DBA_TEST_MONGO_URI='mongodb://dba_admin:...@127.0.0.1:27017/?authSource=admin'.
func TestMongoCollector(t *testing.T) {
	uri := os.Getenv("DBA_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("DBA_TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	conn, err := Mongo{Open: func() (*mongo.Client, error) { return mongo.Connect(options.Client().ApplyURI(uri)) }}.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	trig := []api.DiagTrigger{{Name: "conns", Source: api.DiagSourceServerStatus, Var: "connections.current", Op: ">", Value: 1, Cycles: 1},
		{Name: "cache", Source: api.DiagSourceServerStatus, Var: "wiredTiger.cache.bytes currently in the cache", Op: ">", Value: 1, Cycles: 1}}
	vals, err := conn.Values(ctx, trig)
	if err != nil || vals["conns"] < 1 || vals["cache"] < 1 {
		t.Fatalf("values %v %v", vals, err)
	}
	dir := t.TempDir()
	const prefix = "2026_12_22_01_02_03"
	w := newWriter(dir, prefix, 50<<20, time.UTC)
	at := time.Now()
	conn.Start(ctx, w, at)
	conn.Tick(ctx, w, at)
	conn.Tick(ctx, w, at.Add(time.Second))
	conn.End(ctx, w, at.Add(2*time.Second))
	if errs := w.Errors(); len(errs) > 0 {
		t.Fatalf("errors: %v", errs)
	}
	f := func(k string) *bytes.Reader {
		b, err := os.ReadFile(filepath.Join(dir, prefix+"-"+k))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.NewReader(b)
	}
	s, err := parse.ServerStatusSeries(f("serverstatus"))
	if err != nil || len(s.Times) != 2 || s.Get("connections.current")[0] < 1 {
		t.Fatalf("serverstatus %v", err)
	}
	ops, err := parse.CurrentOps(f("currentop"))
	if err != nil || len(ops) != 2 || len(ops[0].Ops) == 0 {
		t.Fatalf("currentop %v %+v", err, ops)
	}
	for _, k := range []string{"buildinfo", "hostinfo", "cmdline", "mongotop"} {
		if _, err := parse.EJSONPages(f(k)); err != nil {
			t.Errorf("%s: %v", k, err)
		}
	}
	t.Logf("serverstatus %d series; currentop %d ops; rs-status present: %v", len(s.Names), len(ops[0].Ops),
		func() bool { _, err := os.Stat(filepath.Join(dir, prefix+"-rs-status")); return err == nil }())
}

// TestRealProc takes a capture of the server files from the real /proc (Linux, DBA_TEST_REAL_PROC=1)
// and with the engine process named by DBA_TEST_PROCESS.
func TestRealProc(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("DBA_TEST_REAL_PROC") == "" {
		t.Skip("Linux with DBA_TEST_REAL_PROC=1 only")
	}
	c := &Capturer{StateDir: t.TempDir(), Loc: time.Local}
	eng := &Engine{Name: api.EngineMySQL, Process: os.Getenv("DBA_TEST_PROCESS"),
		Connect: func(context.Context) (Conn, error) { return &fakeConn{}, nil }}
	d, err := c.Capture(context.Background(), Request{Engine: eng, Trigger: "manual", RunTime: 3 * time.Second,
		Options: api.DiagOptions{Lsof: true, Pmap: true}})
	if err != nil || d.Status != api.DiagOK {
		t.Fatalf("%v %+v", err, d)
	}
	files := readBundle(t, d.Data)
	for _, k := range []string{"diskstats", "procstat", "procvmstat", "meminfo", "interrupts", "loadavg", "netdev", "netsnmp", "df", "ps"} {
		kindOf(t, files, k)
	}
	if eng.Process != "" {
		l, err := parse.Lsof(bytes.NewReader(kindOf(t, files, "lsof")))
		if err != nil || l.Total == 0 {
			t.Fatalf("lsof %v %+v", err, l)
		}
		t.Logf("lsof total %d deleted %d", l.Total, l.Deleted)
	}
	for n, b := range files {
		t.Logf("%-50s %8d", n, len(b))
	}
	t.Logf("bundle %d bytes, errors %v", d.Size, d.Errors)
	t.Logf("df:\n%s", kindOf(t, files, "df"))
}
