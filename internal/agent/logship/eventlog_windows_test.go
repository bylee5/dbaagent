//go:build windows

package logship

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// TestEventLogRead reads this host's System and Application warnings of the last 3 days; it
// writes nothing. Security needs an administrator (the service runs as LocalSystem).
func TestEventLogRead(t *testing.T) {
	st, err := openPosStore(filepath.Join(t.TempDir(), "logship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	src := logparse.Source{Env: "dev", Host: "win1", Engine: "os", Name: api.LogSrcEventLog, Format: logparse.FormatOf(api.LogSrcEventLog), Managed: true}
	p, err := logparse.NewParser(src)
	if err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	sh := newShipper(src.Name, p, func() Sink { return sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	ev := &eventLogSource{shipper: sh, store: st, backfill: 72 * time.Hour, poll: 200 * time.Millisecond, retry: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); ev.run(ctx) }()
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) && len(sink.messages()) == 0 {
		time.Sleep(200 * time.Millisecond)
	}
	cancel()
	<-done
	stt := sh.status()
	t.Logf("state %s error %q rows %d", stt.State, stt.Error, len(sink.rows))
	if stt.State == api.LogStateFailing {
		t.Fatalf("every channel failed: %s", stt.Error)
	}
	if len(sink.rows) == 0 {
		t.Skip("no warning or error in System/Application in 3 days")
	}
	r := sink.rows[0]
	if r["source"] != api.LogSrcEventLog || r["component"] == "" || r["level"] == "" {
		t.Fatalf("row %v", r)
	}
	if pp, ok := st.get(api.LogSrcEventLog); !ok || pp.Cursor == "" {
		t.Fatalf("position not saved: %+v", pp)
	}
}

// TestEventLogSecurity reads the failed Windows logons (4625) of the last hour from the
// Security channel as query_events FAILED_CONNECT rows. It needs an administrator, as the
// service has (LocalSystem), and a failed logon in the last hour, e.g. from
// `net use \\127.0.0.1\IPC$ /user:nouser wrong`; it writes nothing.
func TestEventLogSecurity(t *testing.T) {
	st, err := openPosStore(filepath.Join(t.TempDir(), "logship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	src := logparse.Source{Env: "dev", Host: "win1", Engine: "os", Name: api.LogSrcEventLog, Format: logparse.FormatOf(api.LogSrcEventLog), Managed: true}
	p, err := logparse.NewParser(src)
	if err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	sh := newShipper(src.Name, p, func() Sink { return sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	ev := &eventLogSource{shipper: sh, store: st, backfill: time.Hour, poll: 200 * time.Millisecond, retry: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); ev.run(ctx) }()
	failed := func() map[string]any {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, r := range sink.rows {
			if r["_table"] == logparse.TableQuery && r["op"] == logparse.OpFailedConnect {
				return r
			}
		}
		return nil
	}
	var row map[string]any
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline) && row == nil; time.Sleep(200 * time.Millisecond) {
		row = failed()
		if e := sh.status().Error; strings.Contains(e, "Security: Access is denied") {
			cancel()
			<-done
			t.Skip("Security needs an administrator: " + e)
		}
	}
	cancel()
	<-done
	stt := sh.status()
	t.Logf("state %s error %q rows %d", stt.State, stt.Error, len(sink.rows))
	if strings.Contains(stt.Error, "Security") {
		t.Fatalf("Security channel: %s", stt.Error)
	}
	if row == nil {
		t.Skip("no failed logon (4625) in the last hour")
	}
	t.Logf("4625 row: user %v client %v retcode %v", row["user"], row["client"], row["retcode"])
	if row["retcode"] != float64(4625) || row["user"] == "" {
		t.Fatalf("row %v", row)
	}
}
