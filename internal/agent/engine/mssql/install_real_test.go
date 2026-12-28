//go:build windows

package mssql

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/mssqlpatch"
	"github.com/bylee5/dbaagent/internal/agent/winpkg"
	"github.com/bylee5/dbaagent/internal/api"
)

// TestRealInstall runs the whole mssql_install job on this host with the Windows defaults
// (docs/mssql-install.md 6, I5): PRECHECK, DOWNLOAD from a loopback copy of the repository,
// SETUP from the ISO, CONFIGURE (fixed port, standard settings, dba_agent, sa disabled) and
// POSTCHECK. It installs a real SQL Server and leaves it installed, so it runs only when asked:
//
//	DBA_TEST_MSSQL_INSTALL   the folder that holds windows/mssql<year>/ (rpmbuilder dist)
//	DBA_TEST_MSSQL_INSTALL_PARAMS  the job params as JSON (default 2019 developer)
//	DBA_TEST_MSSQL_INSTALL_SECRETS the account file to keep for dba_agent (default a temp dir)
//
// It needs an elevated shell and a host with no SQL Server instance.
func TestRealInstall(t *testing.T) {
	dist := os.Getenv("DBA_TEST_MSSQL_INSTALL")
	if dist == "" {
		t.Skip("DBA_TEST_MSSQL_INSTALL not set")
	}
	params := os.Getenv("DBA_TEST_MSSQL_INSTALL_PARAMS")
	if params == "" {
		params = `{"major":2019,"edition":"developer"}`
	}
	secrets := os.Getenv("DBA_TEST_MSSQL_INSTALL_SECRETS")
	if secrets == "" {
		secrets = filepath.Join(t.TempDir(), "mssql.cnf")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.FileServer(http.Dir(dist))}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ctx := context.Background()
	esc := &memEscrow{}
	e := &Engine{Secrets: secrets, Escrow: esc, Lock: &sync.Mutex{}, Find: FindInstances}
	h := Install{Engine: e, Repo: mssqlpatch.Repo{BaseURL: "http://" + ln.Addr().String()},
		Dir: filepath.Join(t.TempDir(), "install"), Services: winpkg.Services{}}
	j := api.Job{ID: "j-install-" + time.Now().Format("20060102T150405"), Type: "mssql_install", Params: json.RawMessage(params)}
	prog := func(m string, f float64) { t.Logf("%3.0f%% %s", f*100, m) }

	start := time.Now()
	if err := h.Precheck(ctx, j, prog); err != nil {
		t.Fatalf("PRECHECK: %v", err)
	}
	raw, err := h.Run(ctx, j, prog)
	t.Logf("result: %s", raw)
	if err != nil {
		t.Fatalf("RUN: %v", err)
	}
	if err := h.Postcheck(ctx, j, prog); err != nil {
		t.Fatalf("POSTCHECK: %v", err)
	}
	var res api.MSSQLInstallResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Login != Login || !res.SADisabled || res.SecretVersion != 1 || len(esc.v[SecretName(Login)]) != 1 {
		t.Fatalf("dba_agent or sa: %+v", res)
	}
	if a, err := ReadAccount(secrets); err != nil || a.Password != esc.v[SecretName(Login)][0] {
		t.Fatalf("account file does not hold the escrowed password: %v", err)
	}
	t.Logf("SQL Server %s %s on TCP %d in %s (reboot required %v)", res.Edition, res.Version, res.Port,
		time.Since(start).Round(time.Second), res.RebootRequired)
}
