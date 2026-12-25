//go:build windows

package mssql

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/winpkg"
)

// TestWinConfigRestart restarts a real local SQL Server instance with the config_apply restart
// path (docs/config-apply.md 9.1). It needs an elevated shell, sqlcmd and Windows
// authentication as sysadmin; DBA_TEST_WIN_RESTART names the instance (SQLEXPRESS). The option
// "user connections" is set, applied by the restart, then put back and restarted again.
func TestWinConfigRestart(t *testing.T) {
	inst := os.Getenv("DBA_TEST_WIN_RESTART")
	if inst == "" {
		t.Skip("DBA_TEST_WIN_RESTART not set")
	}
	ctx := context.Background()
	sqlcmd := func(q string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "sqlcmd", "-E", "-S", `.\`+inst, "-h", "-1", "-W", "-b", "-Q", "SET NOCOUNT ON; "+q).CombinedOutput()
		if err != nil {
			t.Fatalf("sqlcmd %q: %v\n%s", q, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	inUse := func() string {
		return sqlcmd("SELECT value_in_use FROM sys.configurations WHERE name = 'user connections'")
	}
	set := func(v string) {
		sqlcmd("EXEC sp_configure 'show advanced options', 1; RECONFIGURE; EXEC sp_configure 'user connections', " + v + "; RECONFIGURE; EXEC sp_configure 'show advanced options', 0; RECONFIGURE")
	}
	orig := inUse()
	t.Logf("user connections in use: %s", orig)
	h := ConfigApply{Engine: &Engine{}, Services: winpkg.Services{}}
	f := Found{Name: inst, Service: "MSSQL$" + inst}
	prog := func(m string, _ float64) { t.Log(m) }
	restart := func() {
		t.Helper()
		if err := h.restart(ctx, f, prog); err != nil {
			t.Fatal(err)
		}
		for i := 0; ; i++ { // databases recover before logins are taken
			if err := exec.CommandContext(ctx, "sqlcmd", "-E", "-S", `.\`+inst, "-b", "-Q", "SELECT 1").Run(); err == nil {
				return
			} else if i == 90 {
				t.Fatalf("no connection 3 minutes after the restart: %v", err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	set("200")
	if got := inUse(); got != orig {
		t.Fatalf("in use %s before the restart", got)
	}
	restart()
	if got := inUse(); got != "200" {
		t.Fatalf("in use after the restart: %s", got)
	}
	set(orig)
	restart()
	if got := inUse(); got != orig {
		t.Fatalf("not put back: %s", got)
	}
	if active, _ := (winpkg.Services{}).UnitStatus(ctx, f.Service); !active {
		t.Fatal(f.Service + " is not running at the end")
	}
}
