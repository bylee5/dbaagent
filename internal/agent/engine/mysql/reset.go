package mysql

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ResetUnit is the transient unit mysqld runs in without authentication during
// credential_reset (docs/credential-reset.md 3.2).
const ResetUnit = "dba-agent-reset-mysqld"

// Installed reports whether a MySQL server is on the host: my.cnf and mysqld are there.
// credential_reset asks this instead of Managed, which looks at the agent's secret file.
func (r Rotator) Installed(context.Context) bool {
	if _, err := os.Stat(r.Paths.MyCnf); err != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(r.Paths.BinDir, "mysqld"))
	return err == nil
}

// Reset sets new passwords without the current ones: mysqld is restarted with
// --skip-grant-tables --skip-networking in a transient unit, the accounts are changed over
// the socket in one session (FLUSH PRIVILEGES first: after it, new sessions need a password),
// and the server unit is started again. Accounts mysql.user does not have fail one by one.
func (r Rotator) Reset(ctx context.Context, pws map[string]string, prog func(string)) (map[string]error, error) {
	if r.Sys == nil {
		return nil, errors.New("credential_reset needs systemd")
	}
	opts, err := r.serverOptions()
	if err != nil {
		return nil, err
	}
	sock, errLog := opts["socket"], opts["log_error"]
	prog("stopping " + Unit)
	if err := r.Sys.Control(ctx, "stop", Unit); err != nil {
		return nil, err
	}
	argv := []string{filepath.Join(r.Paths.BinDir, "mysqld"), "--defaults-file=" + r.Paths.MyCnf, "--user=mysql",
		"--skip-grant-tables", "--skip-networking"}
	prog("starting mysqld without authentication (--skip-grant-tables --skip-networking)")
	if err := r.Sys.Launch(ctx, ResetUnit, "dba-agent credential_reset: mysqld without authentication", argv); err != nil {
		return nil, errors.Join(err, r.Recover(ctx))
	}
	perAcct, err := r.resetIn(ctx, sock, errLog, pws)
	prog("starting " + Unit + " again")
	if rerr := r.Recover(ctx); rerr != nil {
		return perAcct, errors.Join(err, rerr)
	}
	if err := r.waitAlive(ctx, sock, errLog); err != nil {
		return perAcct, fmt.Errorf("%s after the reset: %w", Unit, err)
	}
	return perAcct, err
}

// resetIn changes the passwords while mysqld runs without authentication.
func (r Rotator) resetIn(ctx context.Context, sock, errLog string, pws map[string]string) (map[string]error, error) {
	if err := r.waitSocket(ctx, sock, errLog); err != nil {
		return nil, err
	}
	out, err := r.cli(ctx, "root", "", sock, []string{"--batch", "--skip-column-names"},
		"SELECT user FROM mysql.user WHERE host = 'localhost';\n")
	if err != nil {
		return nil, err
	}
	have := strings.Fields(out)
	perAcct := map[string]error{}
	var b strings.Builder
	b.WriteString("FLUSH PRIVILEGES;\nSET sql_log_bin = 0;\n")
	var secrets []string
	for a, pw := range pws {
		if !slices.Contains(have, a) {
			perAcct[a] = fmt.Errorf("'%s'@'localhost' does not exist", a)
			continue
		}
		fmt.Fprintf(&b, "ALTER USER '%s'@'localhost' IDENTIFIED BY '%s';\n", a, pw)
		secrets = append(secrets, pw)
	}
	if _, err := r.cli(ctx, "root", "", sock, []string{"--batch"}, b.String()); err != nil {
		return perAcct, fmt.Errorf("%s", redact(err.Error(), secrets...))
	}
	return perAcct, nil
}

// waitSocket waits for the transient mysqld to answer.
func (r Rotator) waitSocket(ctx context.Context, sock, errLog string) error {
	start := time.Now()
	deadline := start.Add(3 * time.Minute)
	for {
		cmd := exec.CommandContext(ctx, filepath.Join(r.Paths.BinDir, "mysqladmin"), "--no-defaults", "--socket="+sock,
			"--connect-timeout=5", "ping")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		if cmd.Run() == nil {
			return nil
		}
		running, failed, _ := r.Sys.UnitState(ctx, ResetUnit)
		if failed || (!running && time.Since(start) > 10*time.Second) {
			return fmt.Errorf("mysqld without authentication did not start: %s\n%s", r.Sys.UnitLog(ctx, ResetUnit), tailFile(errLog, 15))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mysqld without authentication did not answer within 3m:\n%s", tailFile(errLog, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Recover stops the transient mysqld (SIGTERM: a clean shutdown) and starts the server unit.
// It is also what a restarted agent does when it finds a credential_reset cut short.
func (r Rotator) Recover(ctx context.Context) error {
	if r.Sys == nil {
		return nil
	}
	switch running, failed, _ := r.Sys.UnitState(ctx, ResetUnit); {
	case running:
		if err := r.Sys.Control(ctx, "stop", ResetUnit+".service"); err != nil {
			return err
		}
	case failed:
		_ = r.Sys.UnitLog(ctx, ResetUnit) // clears it, so the next reset can use the name
	}
	return r.Sys.Control(ctx, "start", Unit)
}
