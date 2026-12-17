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

	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/s3store"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

type fakeUnits struct {
	restarts []string
	active   func(n int) bool // after the n-th restart
}

func (f *fakeUnits) Control(_ context.Context, action, unit string) error {
	if action != "restart" {
		return errors.New("unexpected " + action)
	}
	f.restarts = append(f.restarts, unit)
	return nil
}

func (f *fakeUnits) UnitStatus(context.Context, string) (bool, bool) {
	return f.active(len(f.restarts)), true
}

// TestConfRestoreJob: docs/conf-backup-redesign.md 13.
func TestConfRestoreJob(t *testing.T) {
	dir := t.TempDir()
	srv := s3test.New(t)
	st := srv.Store(t, "b")
	var reports []api.ConfigChange
	cnf := filepath.Join(dir, "my.cnf")
	w := &configwatch.Watcher{
		Files:     []configwatch.File{{Engine: api.EngineMySQL, Path: cnf}},
		Bucket:    func(context.Context) (*s3store.Store, error) { return st, nil },
		Env:       api.EnvDev,
		Host:      "db1",
		StateFile: filepath.Join(dir, "state.json"),
		Report:    func(c api.ConfigChange) { reports = append(reports, c) },
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(cnf, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(cnf)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// the copy: port 3306 with the password masked
	copy := configfile.RedactAs(configfile.INI, []string{"password"}, "[mysqld]\nport=3306\npassword=old\n")
	params := func(restart bool) json.RawMessage {
		b, _ := json.Marshal(api.ConfRestoreParams{Key: "backups/dev/db1/mysql/config/my.cnf/history/x.json", Engine: api.EngineMySQL,
			Package: api.EngineMySQL, SHA256: configfile.SHA256(copy), Content: copy, Restart: restart, SetID: "cb-1"})
		return b
	}
	units := &fakeUnits{active: func(int) bool { return true }}
	var checked []string
	h := confRestoreJob{w: w, sys: units, Settle: time.Millisecond,
		Validate: func(_ context.Context, _ configwatch.File, c string) error {
			checked = append(checked, c)
			if strings.Contains(c, "bad") {
				return errors.New("bad option")
			}
			return nil
		}}
	ctx := context.Background()
	prog := func(string, float64) {}
	job := api.Job{ID: "j-1", Type: "conf_restore", Params: params(false)}

	// written, the password taken from the file as it is now, the file copied first
	write("[mysqld]\nport=3307\npassword=now\n")
	if err := h.Precheck(ctx, job, prog); err != nil {
		t.Fatal(err)
	}
	raw, err := h.Run(ctx, job, prog)
	var res api.ConfRestoreResult
	if err != nil || json.Unmarshal(raw, &res) != nil || !res.Changed || res.Before == "" || res.Restarted {
		t.Fatalf("%s %v", raw, err)
	}
	if got := read(); got != "[mysqld]\nport=3306\npassword=now\n" {
		t.Fatalf("file %q", got)
	}
	if len(reports) != 1 || reports[0].Kind != api.ConfManual || reports[0].SetID != "cb-1" || reports[0].NewKey != res.Before {
		t.Fatalf("before copy %+v", reports)
	}
	if fi, _ := os.Stat(cnf); fi != nil && fi.Mode().Perm() != 0o600 && os.PathSeparator == '/' {
		t.Fatalf("mode %v", fi.Mode())
	}

	// again: already the copy, nothing written or copied
	raw, err = h.Run(ctx, job, prog)
	if err != nil || json.Unmarshal(raw, &res) != nil || res.Changed || len(reports) != 1 {
		t.Fatalf("%s %v %d", raw, err, len(reports))
	}

	// a masked value the file has no value for: refused, nothing written
	write("[mysqld]\nport=3307\n")
	if _, err := h.Run(ctx, job, prog); err == nil || !strings.Contains(err.Error(), "[mysqld] password") {
		t.Fatalf("missing: %v", err)
	}
	if read() != "[mysqld]\nport=3307\n" {
		t.Fatal("written")
	}

	// the check fails: nothing written
	bad := "[mysqld]\nbad=1\n"
	b, _ := json.Marshal(api.ConfRestoreParams{Key: "k/history/x.json", Engine: api.EngineMySQL, Package: api.EngineMySQL,
		SHA256: configfile.SHA256(bad), Content: bad, SetID: "cb-2"})
	if _, err := h.Run(ctx, api.Job{ID: "j-2", Params: b}, prog); err == nil || !strings.Contains(err.Error(), "bad option") {
		t.Fatalf("check: %v", err)
	}
	if read() != "[mysqld]\nport=3307\n" {
		t.Fatal("written")
	}

	// restart: the service comes up
	write("[mysqld]\nport=3307\npassword=now\n")
	job.Params = params(true)
	raw, err = h.Run(ctx, job, prog)
	if err != nil || json.Unmarshal(raw, &res) != nil || !res.Restarted || res.Unit != "mysqld.service" || len(units.restarts) != 1 {
		t.Fatalf("%s %v %v", raw, err, units.restarts)
	}

	// restart: the service does not come up with the copy, so the old file goes back
	write("[mysqld]\nport=3307\npassword=now\n")
	units.restarts = nil
	units.active = func(n int) bool { return n != 1 }
	if _, err := h.Run(ctx, job, prog); err == nil || !strings.Contains(err.Error(), "the old file is back") {
		t.Fatalf("rollback: %v", err)
	}
	if read() != "[mysqld]\nport=3307\npassword=now\n" || len(units.restarts) != 2 {
		t.Fatalf("rolled back %q %v", read(), units.restarts)
	}

	// no systemd: a restart is refused before anything is done
	if err := (confRestoreJob{w: w}).Precheck(ctx, job, prog); err == nil || !strings.Contains(err.Error(), "no systemd") {
		t.Fatalf("no systemd: %v", err)
	}
	// a file the agent does not back up
	b, _ = json.Marshal(api.ConfRestoreParams{Key: "k", Path: "/etc/passwd", SHA256: configfile.SHA256("x"), Content: "x", SetID: "cb-3"})
	if err := h.Precheck(ctx, api.Job{Params: b}, prog); err == nil || !strings.Contains(err.Error(), "not a file this agent backs up") {
		t.Fatalf("other file: %v", err)
	}
	// a content that is not the copy
	b, _ = json.Marshal(api.ConfRestoreParams{Key: "k", Engine: api.EngineMySQL, SHA256: "00", Content: "x", SetID: "cb-3"})
	if err := h.Precheck(ctx, api.Job{Params: b}, prog); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("sha: %v", err)
	}
}

func TestValidateErrors(t *testing.T) {
	out := "2026-12-16T23:49:49Z 0 [Note] [MY-010747] [Server] Plugin 'FEDERATED' is disabled.\n" +
		"2026-12-16T23:49:49Z 0 [ERROR] [MY-000067] [Server] unknown variable 'bogus=1'.\n" +
		"2026-12-16T23:49:49Z 0 [ERROR] [MY-010119] [Server] Aborting\n"
	if got := validateErrors(out); got != "unknown variable 'bogus=1'." {
		t.Fatalf("%q", got)
	}
	if got := validateErrors("no such file\n"); got != "no such file" {
		t.Fatalf("%q", got)
	}
}

func TestValidateMongodConf(t *testing.T) {
	if err := validateMongodConf("net:\n  port: 27017\nstorage:\n  dbPath: /d\n"); err != nil {
		t.Fatal(err)
	}
	if err := validateMongodConf("nett:\n  port: 1\n"); err == nil || !strings.Contains(err.Error(), "nett") {
		t.Fatalf("unknown: %v", err)
	}
	if err := validateMongodConf("net: [\n"); err == nil {
		t.Fatal("bad yaml")
	}
}
