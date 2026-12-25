package logship

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// fakeSink records the rows it receives; fail makes the next sends fail.
type fakeSink struct {
	mu   sync.Mutex
	rows []map[string]any
	fail int
	perm bool
}

func (*fakeSink) Kind() string { return "fake" }

func (f *fakeSink) Send(_ context.Context, table string, gz []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail > 0 {
		f.fail--
		return &SendError{Permanent: f.perm, RetryAfter: 10 * time.Millisecond, Code: "503", Err: errors.New("busy")}
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return err
	}
	b, _ := io.ReadAll(zr)
	for _, l := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(l, &m); err != nil {
			return err
		}
		m["_table"] = table
		f.rows = append(f.rows, m)
	}
	return nil
}

func (f *fakeSink) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.rows {
		if r["_table"] == logparse.TableLogs {
			out = append(out, fmt.Sprint(r["message"]))
		}
	}
	return out
}

type fileEnv struct {
	t     *testing.T
	dir   string
	path  string
	sink  *fakeSink
	store *posStore
}

func newFileEnv(t *testing.T) *fileEnv {
	dir := t.TempDir()
	st, err := openPosStore(filepath.Join(dir, "logship.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.close() })
	return &fileEnv{t: t, dir: dir, path: filepath.Join(dir, "error.log"), sink: &fakeSink{}, store: st}
}

// start runs a mysql_error reader until the returned stop is called.
func (e *fileEnv) start(backfill time.Duration) (stop func()) {
	return e.startSource(backfill, logparse.Source{Env: "dev", Host: "db1", Engine: "mysql", Name: api.LogSrcMySQLError, Format: logparse.FormatMySQLError})
}

func (e *fileEnv) startSource(backfill time.Duration, src logparse.Source) (stop func()) {
	p, _ := logparse.NewParser(src)
	sh := newShipper(src.Name, p, func() Sink { return e.sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	f := &fileSource{shipper: sh, store: e.store, framer: logparse.NewFramer(src.Format), backfill: backfill,
		poll: 20 * time.Millisecond, retry: 20 * time.Millisecond, path: func() (string, error) { return e.path, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.run(ctx) }()
	return func() { cancel(); <-done }
}

func line(msg string) string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z") + " 0 [Note] [MY-000001] [Server] " + msg + "\n"
}

func (e *fileEnv) append(s string) {
	e.t.Helper()
	f, err := os.OpenFile(e.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		e.t.Fatal(err)
	}
	_ = f.Close()
}

// wait polls until the sink holds want messages in total, or fails.
func (e *fileEnv) wait(want ...string) {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		got := e.sink.messages()
		if len(got) >= len(want) {
			if strings.Join(got, "|") != strings.Join(want, "|") {
				e.t.Fatalf("messages\n got %q\nwant %q", got, want)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("timed out: got %q, want %q", e.sink.messages(), want)
}

func TestFileTailRestartAndRetry(t *testing.T) {
	e := newFileEnv(t)
	e.append(line("before start")) // not read: a first start begins at the end
	stop := e.start(0)
	time.Sleep(100 * time.Millisecond)
	e.append(line("one") + line("two\n  continued"))
	e.wait("one", "two\n  continued") // the last record ends after idleFlush
	stop()

	// written while stopped: read after the restart, nothing twice
	e.append(line("three"))
	e.sink.fail = 2 // two failed sends are retried, the position stays
	stop = e.start(0)
	e.append(line("four"))
	e.wait("one", "two\n  continued", "three", "four")
	stop()
	p, ok := e.store.get(api.LogSrcMySQLError)
	fi, _ := os.Stat(e.path)
	if !ok || p.Off != fi.Size() {
		t.Fatalf("position %+v, file %d", p, fi.Size())
	}
}

func TestFileBackfillAndTruncate(t *testing.T) {
	e := newFileEnv(t)
	old := "2020-01-01T00:00:00.000000Z 0 [Note] [MY-000001] [Server] too old\n"
	e.append(old + line("recent"))
	stop := e.start(time.Hour)
	e.wait("recent")
	// copytruncate: the file is cut and written again from the start
	if err := os.Truncate(e.path, 0); err != nil {
		t.Fatal(err)
	}
	e.append(line("after truncate"))
	e.wait("recent", "after truncate")
	stop()
}

func TestFileRotation(t *testing.T) {
	e := newFileEnv(t)
	stop := e.start(0)
	time.Sleep(100 * time.Millisecond)
	e.append(line("a"))
	e.wait("a")
	// logrotate: rename, then the server opens a new file; the old one gets one more line first
	if err := os.Rename(e.path, e.path+".1"); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(e.path+".1", os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(line("b, late in the old file"))
	_ = f.Close()
	e.append(line("c, new file"))
	e.wait("a", "b, late in the old file", "c, new file")
	stop()

	// rotated while the agent was stopped: the rest of the old file is read first
	e.append(line("d"))
	if err := os.Rename(e.path, e.path+".2"); err != nil {
		t.Fatal(err)
	}
	e.append(line("e"))
	stop = e.start(0)
	e.wait("a", "b, late in the old file", "c, new file", "d", "e")
	stop()
}

// TestFileFollow: PostgreSQL starts a file under a new name each day; the reader moves to it
// once the old file is quiet, and after a restart reads the new file from its start.
func TestFileFollow(t *testing.T) {
	old := followEvery
	followEvery = 50 * time.Millisecond
	t.Cleanup(func() { followEvery = old })
	e := newFileEnv(t)
	e.path = filepath.Join(e.dir, "postgresql-2026-12-24.log")
	cur := func() string { return e.path }
	pg := func(msg string) string {
		return time.Now().Format("2006-01-02 15:04:05 MST") + ":10.0.0.5(5432):app@shop:[42]: LOG:  " + msg + "\n"
	}
	src := logparse.Source{Env: "dev", Host: "db1", Engine: "postgresql", Name: api.LogSrcPostgreSQL,
		Format: logparse.FormatPostgreSQL, Loc: time.Local}
	p, _ := logparse.NewParser(src)
	sh := newShipper(src.Name, p, func() Sink { return e.sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	f := &fileSource{shipper: sh, store: e.store, framer: logparse.NewFramer(src.Format), poll: 20 * time.Millisecond,
		retry: 20 * time.Millisecond, path: func() (string, error) { return cur(), nil }, follow: true}
	start := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); f.run(ctx) }()
		return func() { cancel(); <-done }
	}
	e.append("")
	stop := start()
	time.Sleep(100 * time.Millisecond)
	e.append(pg("a"))
	e.wait("a")
	e.path = filepath.Join(e.dir, "postgresql-2026-12-25.log") // midnight
	e.append(pg("b, new day"))
	e.wait("a", "b, new day")
	stop()
	e.path = filepath.Join(e.dir, "postgresql-2026-12-26.log") // while stopped
	e.append(pg("c"))
	stop = start()
	e.wait("a", "b, new day", "c")
	stop()
}

func TestJournalSource(t *testing.T) {
	dir := t.TempDir()
	st, err := openPosStore(filepath.Join(dir, "logship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	entry := func(c string, prio int, msg string) string {
		b, _ := json.Marshal(map[string]string{"__CURSOR": c, "__REALTIME_TIMESTAMP": fmt.Sprint(time.Now().UnixMicro()),
			"PRIORITY": fmt.Sprint(prio), "MESSAGE": msg, "SYSLOG_IDENTIFIER": "kernel", "_TRANSPORT": "kernel"})
		return string(b) + "\n"
	}
	var mu sync.Mutex
	var calls [][]string
	journal := map[string]string{"": entry("c1", 6, "old"), "c1": entry("c2", 3, "disk error") + entry("c3", 6, "boot")}
	cmd := func(_ context.Context, args []string) (io.ReadCloser, error) {
		mu.Lock()
		calls = append(calls, args)
		mu.Unlock()
		after := ""
		for i, a := range args {
			if a == "--after-cursor" {
				after = args[i+1]
			}
		}
		return io.NopCloser(strings.NewReader(journal[after])), nil
	}
	sink := &fakeSink{}
	src := logparse.Source{Env: "dev", Host: "db1", Engine: "os", Name: api.LogSrcJournalSystem, Format: logparse.FormatJournal}
	p, _ := logparse.NewParser(src)
	sh := newShipper(src.Name, p, func() Sink { return sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	j := &journalSource{shipper: sh, store: st, every: 20 * time.Millisecond, cmd: cmd}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); j.run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(sink.messages()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := sink.messages(); strings.Join(got, "|") != "disk error|boot" {
		t.Fatalf("messages %q", got)
	}
	if p, _ := st.get(api.LogSrcJournalSystem); p.Cursor != "c3" {
		t.Fatalf("cursor %+v", p)
	}
	if !strings.Contains(strings.Join(calls[0], " "), "-n 1") {
		t.Fatalf("first call %v", calls[0])
	}
}

// fakeClient is the controller for Manager tests.
type fakeClient struct {
	mu     sync.Mutex
	plan   api.LogPlan
	err    error
	status []api.LogStatusReport
	sink   *fakeSink
}

func (c *fakeClient) LogPlan(context.Context) (api.LogPlan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.plan, c.err
}

func (c *fakeClient) PostLogStatus(_ context.Context, r api.LogStatusReport) error {
	c.mu.Lock()
	c.status = append(c.status, r)
	c.mu.Unlock()
	return nil
}

func (c *fakeClient) PostLogs(ctx context.Context, table string, gz []byte) error {
	return c.sink.Send(ctx, table, gz)
}

func TestManagerPlan(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "error.log")
	_ = os.WriteFile(logPath, nil, 0o600)
	c := &fakeClient{sink: &fakeSink{}, plan: api.LogPlan{Enabled: true, Sources: []string{api.LogSrcMySQLError, api.LogSrcMongod},
		Sink: api.LogSink{Kind: api.LogSinkDirect, URL: "https://ch:8443", Database: "dba_logs_dev", User: "ingest_dev", Password: "secret-pw"}}}
	m, err := New(Options{Env: api.EnvDev, Host: "db1", StateDir: dir, Client: c, poll: 20 * time.Millisecond,
		Files: func(src string) (string, error) {
			if src == api.LogSrcMySQLError {
				return logPath, nil
			}
			return "", ErrNoEngine
		}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.refresh(ctx)
	if st := m.Status(); len(st) != 1 || st[0].Source != api.LogSrcMySQLError {
		t.Fatalf("status %+v", st) // mongod is not on the server
	}
	if _, ok := m.currentSink().(DirectSink); !ok {
		t.Fatalf("sink %T", m.currentSink())
	}
	b, _ := os.ReadFile(filepath.Join(dir, "log-plan.json"))
	if bytes.Contains(b, []byte("secret-pw")) || !bytes.Contains(b, []byte("ingest_dev")) {
		t.Fatalf("saved plan %s", b)
	}

	// relay plan: rows go through the client
	c.mu.Lock()
	c.plan.Sink = api.LogSink{Kind: api.LogSinkRelay}
	c.mu.Unlock()
	m.refresh(ctx)
	if _, ok := m.currentSink().(RelaySink); !ok {
		t.Fatalf("sink %T", m.currentSink())
	}
	time.Sleep(100 * time.Millisecond)
	f, _ := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(line("via relay"))
	_ = f.Close()
	deadline := time.Now().Add(15 * time.Second)
	for len(c.sink.messages()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := c.sink.messages(); len(got) != 1 || got[0] != "via relay" {
		t.Fatalf("relay rows %q", got)
	}
	m.report(ctx)
	if len(c.status) != 1 || c.status[0].Sources[0].State != api.LogStateOK || c.status[0].Sources[0].Lines != 1 {
		t.Fatalf("report %+v", c.status)
	}

	// turned off: the reader stops
	c.mu.Lock()
	c.plan.Enabled = false
	c.mu.Unlock()
	m.refresh(ctx)
	if st := m.Status(); len(st) != 0 {
		t.Fatalf("after off %+v", st)
	}
	m.stopAll()
	_ = m.store.close()

	// the controller away at start: the saved plan is used
	m2, err := New(Options{Env: api.EnvDev, Host: "db1", StateDir: dir, Client: &fakeClient{err: errors.New("down")},
		Files: func(string) (string, error) { return logPath, nil }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.store.close()
	m2.refresh(ctx)
	if m2.plan == nil || m2.plan.Enabled {
		t.Fatalf("saved plan %+v", m2.plan)
	}
	m2.stopAll()
}

func TestLimit(t *testing.T) {
	if limit(api.LogSrcMySQLGeneral, 0) != 2000 || limit(api.LogSrcMySQLError, 0) != 5000 || limit(api.LogSrcMySQLError, 300) != 300 ||
		limit(api.LogSrcMySQLGeneral, 4000) != 2000 {
		t.Fatal("limits")
	}
}

// utf16leBOM is s as UTF-16LE (surrogates included), with the BOM when bom.
func utf16leBOM(s string, bom bool) []byte {
	var b []byte
	if bom {
		b = append(b, 0xFF, 0xFE)
	}
	for _, r := range utf16.Encode([]rune(s)) {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

func errorlogLine(msg string) string {
	return time.Now().Format("2006-01-02 15:04:05.00") + " spid51      " + msg + "\r\n"
}

// TestErrorlogUTF16: SQL Server's ERRORLOG is UTF-16LE with a BOM; sp_cycle_errorlog renames it
// to ERRORLOG.1 while the agent holds it open (docs/windows-mssql.md 7.1).
func TestErrorlogUTF16(t *testing.T) {
	e := newFileEnv(t)
	e.path = filepath.Join(e.dir, "ERRORLOG")
	write := func(path, s string, bom bool) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(utf16leBOM(s, bom)); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	write(e.path, errorlogLine("before start"), true)
	stop := e.startSource(0, logparse.Source{Env: "dev", Host: "win1", Engine: "mssql", Name: api.LogSrcMSSQLError, Format: logparse.FormatMSSQLError})
	time.Sleep(150 * time.Millisecond)
	write(e.path, errorlogLine("Starting up database 'shop' — 데이터베이스."), false)
	e.wait("Starting up database 'shop' — 데이터베이스.")
	// cycle: rename while the reader has the file open, then a new ERRORLOG
	if err := os.Rename(e.path, e.path+".1"); err != nil {
		t.Fatalf("rename with the reader holding the file: %v", err)
	}
	write(e.path, errorlogLine("Error: 18456, Severity: 14, State: 8.")+errorlogLine("Login failed for user 'app'. Reason: Password did not match. [CLIENT: 10.0.0.5]"), true)
	e.wait("Starting up database 'shop' — 데이터베이스.", "Error: 18456, Severity: 14, State: 8.",
		"Login failed for user 'app'. Reason: Password did not match. [CLIENT: 10.0.0.5]")
	stop()
	var failed int
	for _, r := range e.sink.rows {
		if r["_table"] == logparse.TableQuery && r["op"] == logparse.OpFailedConnect && r["user"] == "app" && r["client"] == "10.0.0.5" {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("FAILED_CONNECT rows %d: %v", failed, e.sink.rows)
	}
}
