package mssql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/mssqlpatch"
	"github.com/bylee5/dbaagent/internal/api"
)

const installTSV = "SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n" +
	"SQLServer2022-KB5000002-x64.exe\tKB5000002\tGDR\t16.0.1140.6\tGDR\t16.0.1000.6\t16.0.1139.9\t2026-07-08\n"

type installFixture struct {
	t         *testing.T
	h         Install
	root      string // the data root (the job's root param)
	instances []Found
	pending   bool
	free      uint64
	code      int
	edition   string // what the installed instance reports
	version   string
	saOff     bool
	setupArgs []string
	ini       string // the configuration file setup saw
	dismounts int
	services  []string
	ports     []string
	mu        sync.Mutex
}

func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	iso := []byte("iso bytes")
	patch := []byte("patch bytes")
	hex1 := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	media := "mssql-2022-16.0.1000.6-standard-x64.iso"
	files := map[string][]byte{
		"/windows/mssql2022/LATEST":                                   []byte("16.0.1000.6\n"),
		"/windows/mssql2022/SHA256SUMS":                               []byte(hex1(iso) + "  " + media + "\n" + hex1(iso) + "  mssql-2022-16.0.1000.6-developer-x64.iso\n"),
		"/windows/mssql2022/" + media:                                 iso,
		"/windows/mssql2022/mssql-2022-16.0.1000.6-developer-x64.iso": iso,
		"/windows/mssql2022-patch/PATCHES.tsv":                        []byte(installTSV),
		"/windows/mssql2022-patch/SHA256SUMS": []byte(hex1(patch) + "  SQLServer2022-KB5000001-x64.exe\n" +
			hex1(patch) + "  SQLServer2022-KB5000002-x64.exe\n"),
		"/windows/mssql2022-patch/SQLServer2022-KB5000001-x64.exe": patch,
		"/windows/mssql2022-patch/SQLServer2022-KB5000002-x64.exe": patch,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	f := &installFixture{t: t, root: filepath.Join(t.TempDir(), "MSSQL"), free: 500 << 30, edition: "Standard Edition (64-bit)", saOff: true}
	mnt := t.TempDir()
	if err := os.WriteFile(filepath.Join(mnt, "setup.exe"), []byte("setup"), 0o600); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(t.TempDir(), "Summary.txt")
	eng := &Engine{Secrets: filepath.Join(t.TempDir(), "mssql.cnf"), Lock: &sync.Mutex{}, Find: func() ([]Found, error) { return f.instances, nil }}
	f.h = Install{Engine: eng, Repo: mssqlpatch.Repo{BaseURL: srv.URL}, Dir: filepath.Join(t.TempDir(), "install"),
		Services: installServices{f},
		Verify:   func(context.Context, string) error { return nil },
		Mount: func(_ context.Context, iso string) (string, func(), error) {
			if _, err := os.Stat(iso); err != nil {
				t.Fatalf("the ISO is not there: %v", err)
			}
			return mnt, func() { f.dismounts++ }, nil
		},
		Builds: func(context.Context, string) ([]string, error) { return []string{"16.0.1000.6"}, nil },
		Pending: func() (bool, []string) {
			return f.pending, map[bool][]string{true: {"PendingFileRenameOperations"}}[f.pending]
		},
		InstallerBusy: func() bool { return false },
		Free:          func(string) (uint64, error) { return f.free, nil },
		Summary:       func(int) string { return summary },
		Memory:        func() (int, int) { return 32768, 16 },
		SetPort: func(instance string, port int) error {
			f.ports = append(f.ports, instance+":"+strconv.Itoa(port))
			return nil
		},
		Exec: func(_ context.Context, exe string, args ...string) (int, error) {
			if filepath.Base(exe) != "setup.exe" { // netsh
				f.services = append(f.services, "netsh "+strings.Join(args, " "))
				return map[bool]int{true: 1, false: 0}[args[2] == "show"], nil
			}
			f.setupArgs = args
			conf := strings.TrimPrefix(args[0], "/ConfigurationFile=")
			b, err := os.ReadFile(conf)
			if err != nil {
				t.Fatalf("configuration file: %v", err)
			}
			f.ini = decodeUTF16(t, b)
			_ = os.WriteFile(summary, []byte("Overall summary:\r\n  Final result: "+map[bool]string{true: "Passed", false: "Failed"}[f.code == 0 || f.code == 3010]+
				"\r\n  Exit code (Decimal): "+strconv.Itoa(f.code)+"\r\n"), 0o600)
			if f.code == 0 || f.code == 3010 {
				f.instances = []Found{{Name: "MSSQLSERVER", Service: "MSSQLSERVER"}}
			}
			return f.code, nil
		},
		Configure: func(_ context.Context, addr, sa string, res *api.MSSQLInstallResult, _ jobrunner.Progress) error {
			if !strings.HasPrefix(addr, "127.0.0.1:") || len(sa) < 20 || !strings.Contains(f.ini, `SAPWD="`+sa+`"`) {
				t.Fatalf("configure %s with a password not from the configuration file", addr)
			}
			res.Login, res.SecretVersion, res.SADisabled = Login, 1, true
			return nil
		},
		Inspect: func(context.Context) (ServerInfo, bool, error) {
			return ServerInfo{Version: f.version, Edition: f.edition}, f.saOff, nil
		},
	}
	return f
}

type installServices struct{ f *installFixture }

func (s installServices) UnitStatus(context.Context, string) (bool, bool) { return true, true }
func (s installServices) Control(_ context.Context, action, unit string) error {
	s.f.services = append(s.f.services, action+" "+unit)
	return nil
}

func decodeUTF16(t *testing.T, b []byte) string {
	if len(b) < 2 || b[0] != 0xff || b[1] != 0xfe || len(b)%2 != 0 {
		t.Fatalf("not UTF-16LE with a byte order mark: % x", b[:min(len(b), 8)])
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 2; i < len(b); i += 2 {
		u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
	}
	return string(utf16.Decode(u))
}

func installJob(t *testing.T, root string, p api.MSSQLInstallParams) api.Job {
	p.Root = root
	b, _ := json.Marshal(p)
	return api.Job{ID: "j-install-1", Type: "mssql_install", Params: b}
}

func TestInstallPrecheck(t *testing.T) {
	ctx := context.Background()
	f := newInstallFixture(t)
	job := installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard"})
	if err := f.h.Precheck(ctx, job, noProg); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		set  func()
		p    api.MSSQLInstallParams
		want string
	}{
		"installed":      {func() { f.instances = []Found{{Name: "SQLEXPRESS"}} }, api.MSSQLInstallParams{Edition: "standard"}, "already installed (SQLEXPRESS)"},
		"restart":        {func() { f.pending = true }, api.MSSQLInstallParams{Edition: "standard"}, "restart the server first"},
		"disk":           {func() { f.free = 10 << 30 }, api.MSSQLInstallParams{Edition: "standard"}, "MB free"},
		"no 2019 media":  {func() {}, api.MSSQLInstallParams{Edition: "standard", Major: 2019}, "LATEST"},
		"no such build":  {func() {}, api.MSSQLInstallParams{Edition: "standard", Build: "16.0.1001.1"}, "not in windows/mssql2022/SHA256SUMS"},
		"no such kb":     {func() {}, api.MSSQLInstallParams{Edition: "standard", PatchKB: "KB5000002"}, "CU-branch patch"},
		"bad edition":    {func() {}, api.MSSQLInstallParams{Edition: "express"}, "standard or developer"},
		"server in yaml": {func() { f.h.Server = "db:1433" }, api.MSSQLInstallParams{Edition: "standard"}, "mssql.server"},
	} {
		f.instances, f.pending, f.free, f.h.Server = nil, false, 500<<30, ""
		c.set()
		if err := f.h.Precheck(ctx, installJob(t, f.root, c.p), noProg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestInstallRun(t *testing.T) {
	ctx := context.Background()

	t.Run("CU slipstreamed", func(t *testing.T) {
		f := newInstallFixture(t)
		f.version = "16.0.4175.1"
		raw, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard", Firewall: true}), noProg)
		if err != nil {
			t.Fatal(err)
		}
		var r api.MSSQLInstallResult
		_ = json.Unmarshal(raw, &r)
		if r.Media != "mssql-2022-16.0.1000.6-standard-x64.iso" || r.PatchKB != "KB5000001" || r.Version != "16.0.4175.1" ||
			!r.SADisabled || r.Login != Login || r.Port != 1433 || r.RebootRequired || !strings.Contains(r.Summary, "Passed") {
			t.Fatalf("%+v", r)
		}
		for _, want := range []string{`ACTION="Install"`, `FEATURES="SQLENGINE"`, `INSTANCENAME="MSSQLSERVER"`, `SECURITYMODE="SQL"`,
			`SQLSYSADMINACCOUNTS="BUILTIN\Administrators"`, `SQLSVCACCOUNT="NT Service\MSSQLSERVER"`, `AGTSVCACCOUNT="NT Service\SQLSERVERAGENT"`,
			`BROWSERSVCSTARTUPTYPE="Disabled"`, `NPENABLED="0"`, `SQLCOLLATION="Korean_Wansung_CI_AS"`,
			`SQLUSERDBDIR="` + f.root + `\Data"`, `SQLTEMPDBDIR="` + f.root + `\TempDB"`, `SQLTEMPDBFILECOUNT="8"`,
			`SQLMAXMEMORY="28672"`, `UpdateEnabled="True"`, `UpdateSource="` + filepath.Join(f.root, "install", "j-install-1", "KB5000001") + `"`} {
			if !strings.Contains(f.ini, want) {
				t.Errorf("configuration file has no %s", want)
			}
		}
		if strings.Contains(string(raw), "SAPWD") || strings.Contains(string(raw), f.saOf()) {
			t.Fatal("the sa password is in the result")
		}
		if _, err := os.Stat(filepath.Join(f.h.Dir, "j-install-1.ini")); !os.IsNotExist(err) {
			t.Fatal("the configuration file stays")
		}
		if _, err := os.Stat(filepath.Join(f.root, "install", "j-install-1")); !os.IsNotExist(err) {
			t.Fatal("the media stays")
		}
		if f.dismounts != 1 || strings.Join(f.ports, ",") != "MSSQLSERVER:1433" {
			t.Fatalf("dismounts %d ports %v", f.dismounts, f.ports)
		}
		if got := strings.Join(f.services, "; "); !strings.HasPrefix(got, "stop SQLSERVERAGENT; restart MSSQLSERVER; start SQLSERVERAGENT; netsh advfirewall firewall show rule name=SQL Server (MSSQLSERVER) TCP 1433; netsh advfirewall firewall add rule") {
			t.Fatalf("services %s", got)
		}
	})

	t.Run("named GDR developer 3010", func(t *testing.T) {
		f := newInstallFixture(t)
		f.code, f.version, f.edition = 3010, "16.0.1140.6", "Developer Edition (64-bit)"
		raw, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "developer", Instance: "DEV01", Port: 14330,
			Patch: "gdr", MaxMemoryMB: 4096}), noProg)
		if err != nil {
			t.Fatal(err)
		}
		var r api.MSSQLInstallResult
		_ = json.Unmarshal(raw, &r)
		if !r.RebootRequired || r.PatchKB != "KB5000002" || len(r.Warnings) == 0 || !strings.Contains(r.Warnings[0], "Developer") {
			t.Fatalf("%+v", r)
		}
		for _, want := range []string{`INSTANCENAME="DEV01"`, `SQLSVCACCOUNT="NT Service\MSSQL$DEV01"`, `AGTSVCACCOUNT="NT Service\SQLAgent$DEV01"`, `SQLMAXMEMORY="4096"`} {
			if !strings.Contains(f.ini, want) {
				t.Errorf("no %s", want)
			}
		}
		if strings.Join(f.ports, ",") != "DEV01:14330" || !strings.Contains(strings.Join(f.services, ";"), "restart MSSQL$DEV01") {
			t.Fatalf("%v %v", f.ports, f.services)
		}
	})

	t.Run("no patch", func(t *testing.T) {
		f := newInstallFixture(t)
		f.version = "16.0.1000.6"
		if _, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard", Patch: "none"}), noProg); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(f.ini, `UpdateEnabled="False"`) || strings.Contains(f.ini, "UpdateSource") {
			t.Fatal(f.ini)
		}
	})

	t.Run("setup fails", func(t *testing.T) {
		f := newInstallFixture(t)
		f.code = 1603
		raw, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard"}), noProg)
		if err == nil || !strings.Contains(err.Error(), "exit code 1603") || !strings.Contains(err.Error(), "Failed") {
			t.Fatal(err)
		}
		var r api.MSSQLInstallResult
		_ = json.Unmarshal(raw, &r)
		if r.ExitCode != 1603 || len(f.ports) != 0 || f.dismounts != 1 {
			t.Fatalf("%+v ports %v", r, f.ports)
		}
	})

	t.Run("wrong media build", func(t *testing.T) {
		f := newInstallFixture(t)
		f.h.Builds = func(context.Context, string) ([]string, error) { return []string{"16.0.1001.1"}, nil }
		if _, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard"}), noProg); err == nil || !strings.Contains(err.Error(), "the name says 16.0.1000.6") {
			t.Fatal(err)
		}
		if f.setupArgs != nil {
			t.Fatal("setup ran")
		}
	})

	t.Run("bad signature", func(t *testing.T) {
		f := newInstallFixture(t)
		f.h.Verify = func(context.Context, string) error { return errors.New("signed by Someone Else") }
		if _, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard"}), noProg); err == nil || f.setupArgs != nil {
			t.Fatal(err)
		}
	})

	t.Run("evaluation", func(t *testing.T) {
		f := newInstallFixture(t)
		f.version, f.edition = "16.0.4175.1", "Enterprise Evaluation Edition (64-bit)"
		if _, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard"}), noProg); err == nil || !strings.Contains(err.Error(), "Evaluation") {
			t.Fatal(err)
		}
	})

	t.Run("sa still on", func(t *testing.T) {
		f := newInstallFixture(t)
		f.version, f.saOff = "16.0.4175.1", false
		if _, err := f.h.Run(ctx, installJob(t, f.root, api.MSSQLInstallParams{Edition: "standard"}), noProg); err == nil || !strings.Contains(err.Error(), "sa is enabled") {
			t.Fatal(err)
		}
	})
}

// saOf is the sa password setup got, from the configuration file it saw.
func (f *installFixture) saOf() string {
	_, after, ok := strings.Cut(f.ini, `SAPWD="`)
	if !ok {
		f.t.Fatal("no SAPWD in the configuration file")
	}
	pw, _, _ := strings.Cut(after, `"`)
	return pw
}

func TestMaxMemory(t *testing.T) {
	for total, want := range map[int]int{0: 0, 4096: 2048, 16384: 12288, 65536: 58983, 262144: 235930} {
		if got := maxMemory(total); got != want {
			t.Errorf("%d: %d, want %d", total, got, want)
		}
	}
}
