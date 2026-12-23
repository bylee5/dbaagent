package logship

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

func fixture(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "logparse", "testdata", rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *fakeSink) changes() (sum map[string]float64, kinds map[string]int, ids map[float64]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sum, kinds, ids = map[string]float64{}, map[string]int{}, map[float64]int{}
	for _, r := range f.rows {
		if r["_table"] != logparse.TableChange {
			continue
		}
		ids[r["row_id"].(float64)]++
		k := r["kind"].(string)
		if k == logparse.ChangeSecurity {
			k += ":" + r["category"].(string)
		}
		kinds[k]++
		if r["kind"] == logparse.ChangeSummary {
			sum[r["db"].(string)+"."+r["object"].(string)+" "+r["op"].(string)] += r["rows"].(float64)
		}
	}
	return
}

func TestBinlogSource(t *testing.T) {
	e := newFileEnv(t)
	dir := filepath.Join(e.dir, "binlog")
	_ = os.MkdirAll(dir, 0o755)
	idx := filepath.Join(dir, "binlog.index")
	first := fixture(t, "binlog/mysql97-compressed.000002")
	second := fixture(t, "binlog/mysql97-gtid.000001")
	_ = os.WriteFile(filepath.Join(dir, "binlog.000001"), first, 0o640)
	_ = os.WriteFile(idx, []byte("./binlog.000001\n"), 0o640)
	clock := newClock(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) // after every fixture minute

	start := func() func() {
		sh := newShipper(api.LogSrcMySQLBinlog, nil, func() Sink { return e.sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), clock.now, 0)
		b := &binlogSource{shipper: sh, store: e.store, poll: 20 * time.Millisecond, retry: 20 * time.Millisecond,
			index: func() (string, error) { return idx, nil },
			sum:   &logparse.BinlogSummary{Env: "prod", Host: "db1", Source: api.LogSrcMySQLBinlog, Managed: true}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); b.run(ctx) }()
		return func() { cancel(); <-done }
	}
	stop := start()
	// the reader starts at the end of binlog.000001: nothing from it
	waitFor(t, "position saved", func() bool { _, ok := e.store.get(api.LogSrcMySQLBinlog); return ok })
	time.Sleep(100 * time.Millisecond)
	if n := len(e.sink.rows); n != 0 {
		t.Fatalf("read before its start: %d rows", n)
	}
	// a new file written in two parts: the first part ends inside an event
	path2 := filepath.Join(dir, "binlog.000002")
	cut := len(second) / 2
	_ = os.WriteFile(path2, second[:cut], 0o640)
	_ = os.WriteFile(idx, []byte("./binlog.000001\n./binlog.000002\n"), 0o640)
	time.Sleep(200 * time.Millisecond)
	f, _ := os.OpenFile(path2, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.Write(second[cut:])
	_ = f.Close()
	waitFor(t, "big insert counted", func() bool { s, _, _ := e.sink.changes(); return s["shop.big insert"] == 12000 })
	waitFor(t, "security rows", func() bool { _, k, _ := e.sink.changes(); return k["security:destroy"] == 4 })
	stop()
	sum, kinds, ids := e.sink.changes()
	t.Logf("summary %v kinds %v", sum, kinds)
	for id, n := range ids {
		if n > 1 {
			t.Errorf("row %v sent %d times", id, n)
		}
	}
	if sum["shop.t insert"] != 3 || kinds["security:dcl"] != 4 || kinds["big_txn"] != 1 || kinds["security:system_table"] != 1 {
		t.Errorf("summary %v kinds %v", sum, kinds)
	}
	if e.sink.rows[0]["host"] != "db1" || e.sink.rows[0]["engine"] != "mysql" {
		t.Errorf("row %v", e.sink.rows[0])
	}
	// a restart sends nothing again
	n := len(e.sink.rows)
	stop = start()
	time.Sleep(300 * time.Millisecond)
	stop()
	if len(e.sink.rows) != n {
		t.Errorf("restart sent %d more rows", len(e.sink.rows)-n)
	}
	// a purged file is a gap; reading goes on with the oldest file listed
	_ = os.WriteFile(idx, []byte("./binlog.000003\n"), 0o640)
	_ = os.WriteFile(filepath.Join(dir, "binlog.000003"), first, 0o640)
	stop = start()
	waitFor(t, "compressed file read", func() bool { s, _, _ := e.sink.changes(); return s["zz.c insert"] == 4 })
	stop()
}

// fakeOplog serves oplog entries from a slice.
type fakeOplog struct {
	mu   sync.Mutex
	docs []bson.Raw
}

func (f *fakeOplog) ts(d bson.Raw) logparse.OplogPos {
	t, i := d.Lookup("ts").Timestamp()
	return logparse.OplogPos{T: t, I: i}
}

func (f *fakeOplog) edge(_ context.Context, newest bool) (logparse.OplogPos, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.docs) == 0 {
		return logparse.OplogPos{}, errNoOplog
	}
	if newest {
		return f.ts(f.docs[len(f.docs)-1]), nil
	}
	return f.ts(f.docs[0]), nil
}

func (f *fakeOplog) after(_ context.Context, from logparse.OplogPos, inclusive bool, limit int) ([]bson.Raw, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []bson.Raw
	for _, d := range f.docs {
		p := f.ts(d)
		if older(from, p) || (inclusive && p == from) {
			out = append(out, d)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeOplog) close() {}

func TestOplogSource(t *testing.T) {
	e := newFileEnv(t)
	var all []bson.Raw
	sc := bufio.NewScanner(bytes.NewReader(fixture(t, "oplog/mongo80.jsonl")))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var d bson.D
		if err := bson.UnmarshalExtJSON(sc.Bytes(), true, &d); err != nil {
			t.Fatal(err)
		}
		raw, _ := bson.Marshal(d)
		all = append(all, raw)
	}
	fo := &fakeOplog{docs: all[:1]} // the oplog before the source starts
	clock := newClock(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	start := func() func() {
		sh := newShipper(api.LogSrcMongoOplog, nil, func() Sink { return e.sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), clock.now, 0)
		o := &oplogSource{shipper: sh, store: e.store, poll: 20 * time.Millisecond, retry: 20 * time.Millisecond,
			connect: func(context.Context) (oplogAPI, error) { return fo, nil },
			sum:     &logparse.OplogSummary{Env: "dev", Host: "db3", Source: api.LogSrcMongoOplog, Managed: true}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); o.run(ctx) }()
		return func() { cancel(); <-done }
	}
	stop := start()
	waitFor(t, "position saved", func() bool { _, ok := e.store.get(api.LogSrcMongoOplog); return ok })
	fo.mu.Lock()
	fo.docs = all
	fo.mu.Unlock()
	waitFor(t, "user admin rows", func() bool { _, k, _ := e.sink.changes(); return k["security:user_admin"] == 5 })
	waitFor(t, "summary", func() bool { s, _, _ := e.sink.changes(); return s["shop.txn insert"] == 50 })
	stop()
	sum, kinds, ids := e.sink.changes()
	t.Logf("summary %v kinds %v", sum, kinds)
	for id, n := range ids {
		if n > 1 {
			t.Errorf("row %v sent %d times", id, n)
		}
	}
	if sum["shop.orders insert"] != 3 {
		t.Errorf("orders insert %v", sum["shop.orders insert"])
	}
	if kinds["security:destroy"] != 5 {
		t.Errorf("kinds %v", kinds)
	}
	n := len(e.sink.rows)
	stop = start()
	time.Sleep(200 * time.Millisecond)
	stop()
	if len(e.sink.rows) != n {
		t.Errorf("restart sent %d more rows", len(e.sink.rows)-n)
	}
}
