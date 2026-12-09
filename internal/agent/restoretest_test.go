package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// fakeRestore records the restore jobs it is given and moves a directory aside like a restore.
type fakeRestore struct {
	dir      string
	modes    []string
	refuse   error
	postFail bool
}

func (f *fakeRestore) Precheck(_ context.Context, j api.Job, _ jobrunner.Progress) error {
	var p api.RestoreParams
	_ = json.Unmarshal(j.Params, &p)
	f.modes = append(f.modes, p.Mode)
	return f.refuse
}

func (f *fakeRestore) Run(_ context.Context, j api.Job, _ jobrunner.Progress) (json.RawMessage, error) {
	var p api.RestoreParams
	_ = json.Unmarshal(j.Params, &p)
	old := filepath.Join(f.dir, "data.before-restore-20261209T000000Z")
	if err := os.MkdirAll(old, 0o700); err != nil {
		return nil, err
	}
	return json.Marshal(api.RestoreResult{Engine: p.Engine, Mode: p.Mode, BackupID: p.BackupID,
		DataBytes: 2 << 30, OldDatadir: old, OldDirs: []string{old}, Schemas: 3})
}

func (f *fakeRestore) Postcheck(context.Context, api.Job, jobrunner.Progress) error {
	if f.postFail {
		return errors.New("exporter down")
	}
	return nil
}

func TestRestoreTestHandler(t *testing.T) {
	dir := t.TempDir()
	fr := &fakeRestore{dir: dir}
	clock := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	var recorded []string
	h := restoreTest{restore: fr, host: "db-test", stateDir: dir, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { clock = clock.Add(90 * time.Second); return clock },
		done: func(engine, source string, took, target time.Duration, _ time.Time) {
			recorded = append(recorded, engine+" "+source+" "+took.String()+" "+target.String())
		}}
	job := func(params string) api.Job {
		return api.Job{ID: "j-1", Type: "restore_test", Params: json.RawMessage(params)}
	}
	prog := func(string, float64) {}
	ctx := context.Background()

	for _, c := range []struct{ params, want string }{
		{`{"engine":"mysql","backup_id":"b1"}`, "source_host is required"},
		{`{"engine":"mysql","source_host":"db-test","backup_id":"b1"}`, "must not be the source"},
		{`{"engine":"mysql","source_host":"db1"}`, "backup_id is empty"},
	} {
		if err := h.Precheck(ctx, job(c.params), prog); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.params, err, c.want)
		}
	}

	ok := job(`{"engine":"mysql","source_host":"db1","backup_id":"b1"}`)
	fr.refuse = errors.New("the target has application schemas (app)")
	if err := h.Precheck(ctx, ok, prog); err == nil || !strings.Contains(err.Error(), "first restore_test on a host needs a server without application data") {
		t.Fatalf("a server with data: %v", err)
	}
	fr.refuse = nil

	fr.postFail = true
	if _, err := h.Run(ctx, ok, prog); err == nil || !strings.Contains(err.Error(), "exporter down") {
		t.Fatalf("a failed check fails the test: %v", err)
	}
	if _, err := os.Stat(restoreTestFile(dir, "mysql")); !os.IsNotExist(err) {
		t.Fatal("no state file after a failure: the next run must still be new-host")
	}
	fr.postFail = false

	raw, err := h.Run(ctx, ok, prog)
	if err != nil {
		t.Fatal(err)
	}
	var res api.RestoreTestResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Seconds != 90 || res.RTOTarget != (4*time.Hour).Seconds() || res.RTOExceeded || res.Source != "db1" ||
		res.DataBytes != 2<<30 || res.GBPerHour != 80 || res.OldDatadir != "" || len(res.OldDirs) != 0 {
		t.Fatalf("result %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "data.before-restore-20261209T000000Z")); !os.IsNotExist(err) {
		t.Fatal("the replaced data should be removed")
	}
	if len(recorded) != 1 || recorded[0] != "mysql db1 1m30s 4h0m0s" {
		t.Fatalf("metrics %v", recorded)
	}
	if l := loadRestoreTests(dir); len(l) != 1 || l[0].Result.BackupID != "b1" {
		t.Fatalf("state %+v", l)
	}

	// the next run replaces what restore_test loaded
	fr.modes = nil
	if err := h.Precheck(ctx, ok, prog); err != nil {
		t.Fatal(err)
	}
	if len(fr.modes) != 1 || fr.modes[0] != api.RestoreInPlace {
		t.Fatalf("modes %v", fr.modes)
	}
}

func TestRTOTarget(t *testing.T) {
	const gb = int64(1) << 30
	for _, c := range []struct {
		engine string
		size   int64
		want   time.Duration
	}{
		{api.EngineMySQL, 10 * gb, 4 * time.Hour},
		{api.EngineMySQL, 500 * gb, 4 * time.Hour},
		{api.EngineMySQL, 501 * gb, 8 * time.Hour},
		{api.EngineMongoDB, 800 * gb, 12 * time.Hour},
		{api.EngineMongoDB, 2048 * gb, 24 * time.Hour},
		{api.EngineMySQL, 3072 * gb, 24 * time.Hour},
	} {
		if got := api.RTOTarget(c.engine, c.size); got != c.want {
			t.Errorf("%s %dGB: %s, want %s", c.engine, c.size/gb, got, c.want)
		}
	}
}
