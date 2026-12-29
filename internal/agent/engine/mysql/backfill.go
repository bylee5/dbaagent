package mysql

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Table point-in-time restores (docs/mysql-ops.md 4): a partial restore loads the chosen
// tables as they were at the backup, then pt-binlog-backfill replays, from the shipped binlogs,
// the row changes of those tables only, from the backup's binlog position up to until.
//
// to-sql writes the changes as plain INSERT, UPDATE and DELETE statements, in the original
// transaction order. Such a file carries no binlog events, so apply does not stop on the target
// being the server that wrote the binlogs (the usual case: the same server), and it needs no
// REPLICATION_APPLIER. The statements get new GTIDs on the target. verify then compares every
// row the range touched with its final state in the binlogs.

// needBackfill: pt-binlog-backfill is installed.
func (e *Engine) needBackfill(ctx context.Context) error {
	t, _ := catalog.TablePITRTool(api.EngineMySQL)
	inst, err := e.Pkg.Installed(ctx, t.Package)
	if err != nil {
		return err
	}
	if inst == nil {
		return fmt.Errorf("table point-in-time restores need %s: install it from the server edit page (tool_install)", t.Package)
	}
	return nil
}

// backfillTables is --include: schema.table as is, a schema as schema.*.
func backfillTables(include []string) string {
	out := make([]string, 0, len(include))
	for _, s := range include {
		if !strings.Contains(s, ".") {
			s += ".*"
		}
		out = append(out, s)
	}
	return strings.Join(out, ",")
}

// backfillRange is the range of the binlogs to replay: from the backup's position in its first
// file up to until (UTC, like mysqlbinlog --stop-datetime: events from until on are left out).
func backfillRange(files []string, startPos int64, until time.Time) []string {
	return []string{"--start-file", filepath.Base(files[0]), "--start-position", strconv.FormatInt(startPos, 10),
		"--stop-datetime", until.UTC().Format("2006-01-02 15:04:05")}
}

// backfill replays the included tables' changes onto the restored tables and verifies them.
func (h Restore) backfill(ctx context.Context, work string, files []string, pl restorePlan) (*api.BackfillResult, error) {
	target := "F=" + h.Paths.Secrets
	tables := backfillTables(pl.p.Include)
	rng := backfillRange(files, pl.m.Position.BinlogPos, *pl.p.Until)
	common := []string{"--mysqlbinlog", filepath.Join(h.Paths.BinDir, "mysqlbinlog"), "--target", target}
	sqlFile := filepath.Join(work, "pitr-tables.sql")

	args := append([]string{"to-sql"}, common...)
	args = append(args, rng...)
	args = append(args, "--include", tables, "-o", sqlFile)
	if _, err := h.runBackfill(ctx, work, append(args, files...)); err != nil {
		return nil, fmt.Errorf("pt-binlog-backfill to-sql: %w", err)
	}
	res := &api.BackfillResult{Tables: tables}
	var err error
	if res.Statements, err = countStatements(sqlFile); err != nil {
		return nil, err
	}

	if res.Statements > 0 {
		args = append([]string{"apply"}, common...)
		args = append(args, "--execute", "--stop-on-error", "--log-dir", filepath.Join(work, "apply-logs"), sqlFile)
		if _, err := h.runBackfill(ctx, work, args); err != nil {
			return nil, fmt.Errorf("pt-binlog-backfill apply: %w", err)
		}
	}

	args = append([]string{"verify"}, common...)
	args = append(args, rng...)
	args = append(args, "--include", tables)
	out, err := h.runBackfill(ctx, work, append(args, files...))
	if err != nil {
		return nil, fmt.Errorf("pt-binlog-backfill verify: %w", err)
	}
	res.Verify = lastLines(out, 1)
	return res, nil
}

// runBackfill runs pt-binlog-backfill in the work directory. Exit status 0 only is success: 1
// is failed changes, differences or conflicts, 2 an error or a safety stop, 3 not finished.
func (e *Engine) runBackfill(ctx context.Context, work string, args []string) (string, error) {
	out, code, err := e.backfillStatus(ctx, work, args)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit status %d: %s", code, lastLines(out, 15))
	}
	return out, err
}

// backfillStatus runs pt-binlog-backfill and returns its output and exit status; err is a run
// that did not exit (not found, killed).
func (e *Engine) backfillStatus(ctx context.Context, work string, args []string) (string, int, error) {
	cmd := exec.CommandContext(ctx, e.Paths.Backfill, args...)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C", "HOME="+work)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.Exited() {
		return out.String(), ee.ExitCode(), nil
	}
	if err != nil {
		return out.String(), -1, fmt.Errorf("%v: %s", err, lastLines(out.String(), 15))
	}
	return out.String(), 0, nil
}

// countStatements counts the row change statements of a to-sql file.
func countStatements(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<30)
	for sc.Scan() {
		l := sc.Bytes()
		if bytes.HasPrefix(l, []byte("INSERT ")) || bytes.HasPrefix(l, []byte("UPDATE ")) || bytes.HasPrefix(l, []byte("DELETE ")) {
			n++
		}
	}
	return n, sc.Err()
}
