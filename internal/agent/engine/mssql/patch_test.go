package mssql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/mssqlpatch"
	"github.com/bylee5/dbaagent/internal/api"
)

// TestMain lets the test binary play Microsoft's installer (docs/mssql-patch.md 7): with
// DBA_FAKE_INSTALLER set it writes Summary.txt, notes its arguments and exits with that code.
func TestMain(m *testing.M) {
	if code := os.Getenv("DBA_FAKE_INSTALLER"); code != "" {
		n, _ := strconv.Atoi(code)
		_ = os.WriteFile(os.Getenv("DBA_FAKE_SUMMARY"), []byte("\ufeffOverall summary:\r\n  Final result:                  "+
			map[bool]string{true: "Passed", false: "Failed: see details below"}[n == 0 || n == 3010]+
			"\r\n  Exit code (Decimal):           "+code+"\r\n  Requested action:              Patch\r\n  Other line\r\n"), 0o600)
		_ = os.WriteFile(os.Getenv("DBA_FAKE_ARGS"), []byte(strings.Join(os.Args[1:], " ")), 0o600)
		os.Exit(n)
	}
	os.Exit(m.Run())
}

const patchTSV = "SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n" +
	"SQLServer2022-KB5000002-x64.exe\tKB5000002\tGDR\t16.0.1140.6\tGDR\t16.0.1000.6\t16.0.1139.9\t2026-07-08\n"

type patchFixture struct {
	t        *testing.T
	h        Patch
	mu       sync.Mutex
	build    string
	dbs      []api.InstanceDB
	failOpen int // Inspect fails this many more times (18401)
	pending  bool
	restarts []string
	agentOn  bool
	started  []string
	saved    json.RawMessage
}

type patchServices struct{ f *patchFixture }

func (s patchServices) UnitStatus(_ context.Context, unit string) (bool, bool) {
	return s.f.agentOn && unit == "SQLAgent$SQLEXPRESS", true
}
func (s patchServices) Control(_ context.Context, action, unit string) error {
	s.f.started = append(s.f.started, action+" "+unit)
	if action == "start" {
		s.f.agentOn = true
	}
	return nil
}

// newPatchFixture serves the repository with installer as both patches' file.
func newPatchFixture(t *testing.T, installer []byte) *patchFixture {
	sum := sha256.Sum256(installer)
	sums := ""
	for _, f := range []string{"SQLServer2022-KB5000001-x64.exe", "SQLServer2022-KB5000002-x64.exe"} {
		sums += hex.EncodeToString(sum[:]) + "  " + f + "\n"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch base := filepath.Base(r.URL.Path); base {
		case "PATCHES.tsv":
			_, _ = w.Write([]byte(patchTSV))
		case "SHA256SUMS":
			_, _ = w.Write([]byte(sums))
		case "SQLServer2022-KB5000001-x64.exe", "SQLServer2022-KB5000002-x64.exe":
			w.Header().Set("Content-Length", strconv.Itoa(len(installer)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(installer)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	secrets := filepath.Join(t.TempDir(), "mssql.cnf")
	_ = os.WriteFile(secrets, []byte("x"), 0o600)
	f := &patchFixture{t: t, build: "16.0.1000.6", dbs: []api.InstanceDB{{Name: "master", State: "ONLINE"}, {Name: "shop", State: "ONLINE"}, {Name: "old", State: "OFFLINE"}}}
	eng := &Engine{Secrets: secrets, Lock: &sync.Mutex{}, Find: func() ([]Found, error) {
		return []Found{{Name: "SQLEXPRESS", Service: "MSSQL$SQLEXPRESS", Running: true}}, nil
	}}
	summary := filepath.Join(t.TempDir(), "Summary.txt")
	f.h = Patch{Engine: eng, Repo: mssqlpatch.Repo{BaseURL: srv.URL}, Dir: filepath.Join(t.TempDir(), "patch"),
		Services: patchServices{f},
		Verify:   func(context.Context, string) error { return nil },
		Pending: func() (bool, []string) {
			return f.pending, map[bool][]string{true: {"Session Manager\\PendingFileRenameOperations"}}[f.pending]
		},
		InstallerBusy: func() bool { return false },
		Free:          func(string) (uint64, error) { return 100 << 30, nil },
		Restart: func(_ context.Context, reason string) error {
			f.restarts = append(f.restarts, reason)
			return nil
		},
		Summary: func(int) string { return summary },
		Poll:    time.Millisecond, Connect: 2 * time.Second,
		Inspect: func(context.Context) (ServerInfo, []api.InstanceDB, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.failOpen > 0 {
				f.failOpen--
				return ServerInfo{}, nil, errors.New("mssql: Login failed for user 'dba_agent'. Reason: Server is in script upgrade mode. (18401)")
			}
			return ServerInfo{Version: f.build, Major: api.BuildMajor(f.build), Instance: "SQLEXPRESS"}, append([]api.InstanceDB(nil), f.dbs...), nil
		},
	}
	return f
}

// fakeExec is an installer that moves the build and exits with code.
func (f *patchFixture) fakeExec(code int, to string, args *[]string) func(context.Context, string, ...string) (int, error) {
	return func(_ context.Context, exe string, a ...string) (int, error) {
		if _, err := os.Stat(exe); err != nil {
			f.t.Fatalf("the installer is not there: %v", err)
		}
		*args = a
		f.mu.Lock()
		if to != "" {
			f.build = to
		}
		f.mu.Unlock()
		return code, nil
	}
}

func patchJob(p api.MSSQLPatchParams) api.Job {
	b, _ := json.Marshal(p)
	return api.Job{ID: "j-patch", Type: "mssql_patch", Params: b}
}

func noProg(string, float64) {}

func TestPatchPrecheck(t *testing.T) {
	f := newPatchFixture(t, []byte("installer"))
	ctx := context.Background()
	ok := api.MSSQLPatchParams{KB: "KB5000002"}
	if err := f.h.Precheck(ctx, patchJob(ok), noProg); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		p    api.MSSQLPatchParams
		set  func()
		want string
	}{
		"bad kb":        {api.MSSQLPatchParams{KB: "5000002"}, nil, "not KB"},
		"bad reboot":    {api.MSSQLPatchParams{KB: "KB5000002", Reboot: "now"}, nil, "notify or auto"},
		"unknown kb":    {api.MSSQLPatchParams{KB: "KB5999999"}, nil, "not in windows/mssql2022-patch"},
		"branch change": {api.MSSQLPatchParams{KB: "KB5000001"}, nil, "allow_branch_change"},
		"out of range":  {ok, func() { f.build = "16.0.1139.10" }, "applies to builds"},
		"up to date":    {ok, func() { f.build = "16.0.1140.6" }, "nothing newer"},
		"other major":   {ok, func() { f.build = "15.0.2000.5" }, "is for SQL Server major 16"},
		"reboot":        {ok, func() { f.pending = true }, "restart the server first"},
		"installer":     {ok, func() { f.h.InstallerBusy = func() bool { return true } }, "another installer"},
		"disk":          {ok, func() { f.h.Free = func(string) (uint64, error) { return 1 << 30, nil } }, "MB free"},
		"not adopted":   {ok, func() { os.Remove(f.h.Secrets) }, "not adopted"},
	} {
		g := newPatchFixture(t, []byte("installer"))
		f = g
		if tc.set != nil {
			tc.set()
		}
		if err := f.h.Precheck(ctx, patchJob(tc.p), noProg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	f = newPatchFixture(t, []byte("installer"))
	if err := f.h.Precheck(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000001", AllowBranchChange: true}), noProg); err != nil {
		t.Fatalf("CU with allow_branch_change: %v", err)
	}
}

func TestPatchRun(t *testing.T) {
	ctx := context.Background()
	t.Run("success", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		f.agentOn = true
		var args []string
		f.h.Exec = f.fakeExec(0, "16.0.1140.6", &args)
		exec := f.h.Exec
		f.h.Exec = func(ctx context.Context, exe string, a ...string) (int, error) {
			f.agentOn = false // the installer stopped SQL Server Agent
			f.failOpen = 3    // and 18401 while the upgrade scripts run
			return exec(ctx, exe, a...)
		}
		raw, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg)
		if err != nil {
			t.Fatal(err)
		}
		var r api.MSSQLPatchResult
		_ = json.Unmarshal(raw, &r)
		if r.From != "16.0.1000.6" || r.To != "16.0.1140.6" || r.ExitCode != 0 || r.RebootRequired || r.Rebooted {
			t.Fatalf("%+v", r)
		}
		if strings.Join(args, " ") != "/quiet /IAcceptSQLServerLicenseTerms /Action=Patch /InstanceName=SQLEXPRESS" {
			t.Fatalf("args %q", args)
		}
		if len(f.started) != 1 || f.started[0] != "start SQLAgent$SQLEXPRESS" {
			t.Fatalf("SQL Server Agent: %v", f.started)
		}
		if _, err := os.Stat(filepath.Join(f.h.Dir, "KB5000002")); !os.IsNotExist(err) {
			t.Fatal("the download stayed")
		}
		if err := f.h.Postcheck(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("3010 notify", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		f.h.Exec = f.fakeExec(3010, "16.0.1140.6", &args)
		raw, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg)
		var r api.MSSQLPatchResult
		_ = json.Unmarshal(raw, &r)
		if err != nil || !r.RebootRequired || r.Rebooted || len(f.restarts) != 0 || !strings.Contains(strings.Join(r.RebootReasons, " "), "3010") {
			t.Fatalf("%+v %v %v", r, err, f.restarts)
		}
	})
	t.Run("3010 auto", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		f.h.Exec = f.fakeExec(3010, "16.0.1140.6", &args)
		var saved json.RawMessage
		cctx := jobrunner.WithCheckpoint(ctx, func(b json.RawMessage) error { saved = b; return nil })
		_, err := f.h.Run(cctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002", Reboot: api.PatchRebootAuto}), noProg)
		if !errors.Is(err, jobrunner.ErrHandoff) || len(f.restarts) != 1 || saved == nil {
			t.Fatalf("%v %v %s", err, f.restarts, saved)
		}
		// the next agent after the restart
		f.failOpen = 2
		raw, err := f.h.Resume(ctx, api.Job{}, saved, noProg)
		var r api.MSSQLPatchResult
		_ = json.Unmarshal(raw, &r)
		if err != nil || !r.Rebooted || r.RebootRequired || r.To != "16.0.1140.6" {
			t.Fatalf("%+v %v", r, err)
		}
	})
	t.Run("no reboot needed with auto", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		f.h.Exec = f.fakeExec(0, "16.0.1140.6", &args)
		if _, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002", Reboot: api.PatchRebootAuto}), noProg); err != nil || len(f.restarts) != 0 {
			t.Fatalf("%v %v", err, f.restarts)
		}
	})
	t.Run("installer fails", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		f.h.Exec = f.fakeExec(1603, "", &args)
		_ = os.WriteFile(f.h.summaryFile(16), []byte("Overall summary:\n  Final result:   Failed: see details below\n  Exit code (Decimal):  -2068052310\n"), 0o600)
		raw, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg)
		var r api.MSSQLPatchResult
		_ = json.Unmarshal(raw, &r)
		if err == nil || !strings.Contains(err.Error(), "exit code 1603") || r.ExitCode != 1603 || !strings.Contains(r.Summary, "Failed") {
			t.Fatalf("%+v %v", r, err)
		}
	})
	t.Run("wrong build after", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		f.h.Exec = f.fakeExec(0, "", &args)
		if _, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg); err == nil || !strings.Contains(err.Error(), "brings 16.0.1140.6") {
			t.Fatal(err)
		}
	})
	t.Run("database offline after", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		exec := f.fakeExec(0, "16.0.1140.6", &args)
		f.h.Exec = func(ctx context.Context, exe string, a ...string) (int, error) {
			f.dbs[1].State = "RECOVERY_PENDING"
			return exec(ctx, exe, a...)
		}
		if _, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg); err == nil || !strings.Contains(err.Error(), "shop RECOVERY_PENDING") {
			t.Fatal(err)
		}
	})
	t.Run("no logins", func(t *testing.T) {
		f := newPatchFixture(t, []byte("installer"))
		var args []string
		f.h.Exec = f.fakeExec(0, "16.0.1140.6", &args)
		f.h.Connect = 30 * time.Millisecond
		f.failOpen = 1 << 30
		if _, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg); err == nil || !strings.Contains(err.Error(), "18401") {
			t.Fatal(err)
		}
		f.failOpen = 0
	})
}

// TestPatchRealProcess runs the test binary as the installer through the default Exec: the
// exit codes come from a real process.
func TestPatchRealProcess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.ToLower(self), ".exe") && os.PathSeparator == '\\' {
		t.Skip("not an exe")
	}
	ctx := context.Background()
	for _, tc := range []struct {
		code   int
		ok     bool
		reboot bool
	}{{0, true, false}, {3010, true, true}, {1603, false, false}} {
		f := newPatchFixture(t, bin)
		argsFile := filepath.Join(t.TempDir(), "args")
		t.Setenv("DBA_FAKE_INSTALLER", fmt.Sprint(tc.code))
		t.Setenv("DBA_FAKE_SUMMARY", f.h.summaryFile(16))
		t.Setenv("DBA_FAKE_ARGS", argsFile)
		if tc.ok {
			f.build = "16.0.1000.6"
			inspect := f.h.Inspect
			f.h.Inspect = func(ctx context.Context) (ServerInfo, []api.InstanceDB, error) {
				if _, err := os.Stat(argsFile); err == nil { // the "installer" ran
					f.mu.Lock()
					f.build = "16.0.1140.6"
					f.mu.Unlock()
				}
				return inspect(ctx)
			}
			f.h.Connect = 15 * time.Second
		}
		raw, err := f.h.Run(ctx, patchJob(api.MSSQLPatchParams{KB: "KB5000002"}), noProg)
		var r api.MSSQLPatchResult
		_ = json.Unmarshal(raw, &r)
		if (err == nil) != tc.ok || r.ExitCode != tc.code || r.RebootRequired != tc.reboot || !strings.Contains(r.Summary, "Exit code (Decimal): "+fmt.Sprint(tc.code)) {
			t.Fatalf("exit %d: %+v %v", tc.code, r, err)
		}
		if a, _ := os.ReadFile(argsFile); !strings.Contains(string(a), "/Action=Patch /InstanceName=SQLEXPRESS") {
			t.Fatalf("args %q", a)
		}
	}
}

func TestBackupOnly(t *testing.T) {
	dbs := []api.InstanceDB{{Name: "master"}, {Name: "model"}, {Name: "msdb"}, {Name: "shop"}}
	if got, err := only(dbs, nil); err != nil || len(got) != 4 {
		t.Fatal(got, err)
	}
	got, err := only(dbs, api.MSSQLSystemDBs)
	if err != nil || len(got) != 3 || got[2].Name != "msdb" {
		t.Fatal(got, err)
	}
	if _, err := only(dbs, []string{"MASTER", "nope"}); err == nil {
		t.Fatal("a missing database was left out quietly")
	}
}
