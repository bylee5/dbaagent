package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// FailoverBackfill (docs/ha.md 7.8) runs on the new source after a replica was promoted by hand
// because its source failed. The old source, back up and read-only, may hold transactions the
// replica never received: the GTIDs in its gtid_executed that the new source lacks.
//
// The agent reads those transactions' binlogs from the old source as the replication account
// (mysqlbinlog BINLOG-DUMP-GTIDS: the old source sends only from the first missing transaction),
// then pt-binlog-backfill checks every row they change against the new source (conflicts). With
// Execute and no conflict it replays them as plain statements (to-sql, apply: new GTIDs on the
// new source, which its replicas receive) and verifies. Nothing is written when a row conflicts.
type FailoverBackfill struct {
	*Engine
	Key Opener
}

func parseFailoverBackfill(j api.Job, k Opener) (api.FailoverBackfillParams, string, error) {
	var p api.FailoverBackfillParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, "", fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMySQL {
		return p, "", fmt.Errorf("engine %q: failover_backfill is for mysql", p.Engine)
	}
	if !peerAddr.MatchString(p.Peer) {
		return p, "", fmt.Errorf("peer %q is not host:port", p.Peer)
	}
	for _, s := range append(append([]string{}, p.Include...), p.Exclude...) {
		if !includeRE.MatchString(s) {
			return p, "", fmt.Errorf("include/exclude %q: give schema or schema.table", s)
		}
	}
	pw, err := openPassword(k, p.Password)
	return p, pw, err
}

// fbCheck: this server is a writable source, the tool is there, and the old source is another
// server that no longer takes writes.
func (h FailoverBackfill) fbCheck(ctx context.Context, db, peer *sql.DB, peerAddr string) error {
	if err := h.needBackfill(ctx); err != nil {
		return err
	}
	r, err := readReplication(ctx, db)
	if err != nil {
		return err
	}
	if r.Role == api.RoleReplica {
		return fmt.Errorf("this server is a replica (source %s): run it on the promoted source", r.Source)
	}
	var ro int
	var uuid string
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.read_only, @@server_uuid").Scan(&ro, &uuid); err != nil {
		return err
	}
	if ro != 0 {
		return errors.New("this server is read-only: it is not the source")
	}
	var sro int
	var peerUUID string
	if err := peer.QueryRowContext(ctx, "SELECT @@GLOBAL.super_read_only, @@server_uuid").Scan(&sro, &peerUUID); err != nil {
		return err
	}
	if peerUUID == uuid {
		return fmt.Errorf("%s is this server", peerAddr)
	}
	if sro != 1 {
		return fmt.Errorf("%s still takes writes (super_read_only is off): fence it first (SET GLOBAL super_read_only = ON)", peerAddr)
	}
	return nil
}

func (h FailoverBackfill) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, pw, err := parseFailoverBackfill(j, h.Key)
	if err != nil {
		return err
	}
	if !h.managed() {
		return errors.New("MySQL is not managed by the agent on this host")
	}
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	peer, err := openPeer(ctx, p.Peer, pw)
	if err != nil {
		return err
	}
	defer peer.Close()
	return h.fbCheck(ctx, db, peer, p.Peer)
}

func (h FailoverBackfill) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, pw, err := parseFailoverBackfill(j, h.Key)
	if err != nil {
		return nil, err
	}
	db, err := h.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	peer, err := openPeer(ctx, p.Peer, pw)
	if err != nil {
		return nil, err
	}
	defer peer.Close()
	if err := h.fbCheck(ctx, db, peer, p.Peer); err != nil {
		return nil, err
	}
	var res api.FailoverBackfillResult
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }

	var mine, theirs string
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&mine); err != nil {
		return nil, err
	}
	if err := peer.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&theirs); err != nil {
		return nil, err
	}
	mine, theirs = strings.ReplaceAll(mine, "\n", ""), strings.ReplaceAll(theirs, "\n", "")
	if err := db.QueryRowContext(ctx, "SELECT GTID_SUBTRACT(?, ?)", theirs, mine).Scan(&res.Missing); err != nil {
		return nil, err
	}
	res.Missing = strings.ReplaceAll(res.Missing, "\n", "")
	if res.Missing == "" {
		prog("the old source has no transaction this server lacks", 0.9)
		return result(), nil
	}
	prog("transactions only "+p.Peer+" has: "+res.Missing, 0.1)

	work := filepath.Join(h.TmpDir, "failover-backfill-"+j.ID)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	files, err := h.fetchPeerBinlogs(ctx, peer, p.Peer, pw, mine, work)
	if err != nil {
		return result(), err
	}
	res.Files = len(files)
	prog(fmt.Sprintf("read %d binlog file(s) from %s", len(files), p.Peer), 0.3)

	common := []string{"--mysqlbinlog", filepath.Join(h.Paths.BinDir, "mysqlbinlog"), "--target", "F=" + h.Paths.Secrets}
	tables := []string{"--include-gtids", res.Missing}
	if len(p.Include) > 0 {
		tables = append(tables, "--include", backfillTables(p.Include))
	}
	if len(p.Exclude) > 0 {
		tables = append(tables, "--exclude", backfillTables(p.Exclude))
	}

	prog("checking the rows these transactions change on this server", 0.4)
	args := append(append(append([]string{"conflicts"}, common...), tables...), files...)
	out, code, err := h.backfillStatus(ctx, work, args)
	switch {
	case err != nil:
		return result(), fmt.Errorf("pt-binlog-backfill conflicts: %w", err)
	case code == 1:
		res.Conflicts, res.Report = true, conflictTable(out)
	case code != 0:
		return result(), fmt.Errorf("pt-binlog-backfill conflicts: exit status %d: %s", code, lastLines(out, 15))
	default:
		res.Report = conflictTable(out)
	}

	sqlFile := filepath.Join(work, "failover.sql")
	args = append(append(append([]string{"to-sql"}, common...), tables...), "-o", sqlFile)
	if _, err := h.runBackfill(ctx, work, append(args, files...)); err != nil {
		return result(), fmt.Errorf("pt-binlog-backfill to-sql: %w", err)
	}
	if res.Statements, err = countStatements(sqlFile); err != nil {
		return result(), err
	}
	if !p.Execute || res.Statements == 0 {
		return result(), nil
	}
	if res.Conflicts {
		return result(), fmt.Errorf("rows on this server differ from what the old source's changes expect: nothing applied (%s; run without --execute for the report)", conflictTotals(res.Report))
	}

	prog(fmt.Sprintf("applying %d row change(s)", res.Statements), 0.6)
	args = append(append([]string{"apply"}, common...), "--execute", "--stop-on-error", "--log-dir", filepath.Join(work, "apply-logs"), sqlFile)
	if _, err := h.runBackfill(ctx, work, args); err != nil {
		return result(), fmt.Errorf("pt-binlog-backfill apply: %w", err)
	}
	res.Applied = true
	args = append(append(append([]string{"verify"}, common...), tables...), files...)
	out, err = h.runBackfill(ctx, work, args)
	if err != nil {
		return result(), fmt.Errorf("pt-binlog-backfill verify: %w", err)
	}
	res.Verify = lastLines(out, 1)
	return result(), nil
}

// conflictTable is the table part of a conflicts report (TABLE header through TOTAL, at most
// 40 lines) and its last line, the verdict.
func conflictTable(out string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	var keep []string
	in := false
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) > 0 && f[0] == "TABLE" {
			in = true
		}
		if in && len(keep) < 40 {
			keep = append(keep, l)
		}
		if in && len(f) > 0 && f[0] == "TOTAL" {
			break
		}
	}
	if len(lines) > 0 {
		keep = append(keep, lines[len(lines)-1])
	}
	return strings.Join(keep, "\n")
}

// conflictTotals names the TOTAL counts of a conflicts report.
func conflictTotals(report string) string {
	names := []string{"rows", "ok", "changed", "missing", "exists", "same"}
	for _, l := range strings.Split(report, "\n") {
		if f := strings.Fields(l); len(f) == len(names)+1 && f[0] == "TOTAL" {
			var parts []string
			for i, n := range names {
				parts = append(parts, n+" "+f[i+1])
			}
			return strings.Join(parts, ", ")
		}
	}
	return lastLines(report, 1)
}

// Postcheck: the server still answers as dba_agent.
func (h FailoverBackfill) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}

// fetchPeerBinlogs copies the old source's binlogs that hold transactions beyond have (this
// server's gtid_executed): mysqlbinlog asks with COM_BINLOG_DUMP_GTID, so the old source skips
// the files before the first such transaction. The login goes in an option file (never argv).
func (h FailoverBackfill) fetchPeerBinlogs(ctx context.Context, peer *sql.DB, addr, pw, have, work string) ([]string, error) {
	logs, err := queryMaps(ctx, peer, "SHOW BINARY LOGS")
	if err != nil {
		return nil, fmt.Errorf("SHOW BINARY LOGS on %s: %w", addr, err)
	}
	if len(logs) == 0 {
		return nil, fmt.Errorf("%s has no binary logs", addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	cnf := filepath.Join(work, "peer.cnf")
	login := fmt.Sprintf("[client]\nuser=%s\npassword=%s\nhost=%s\nport=%s\nssl-mode=REQUIRED\n", api.ReplUser, optionValue(pw), host, port)
	if err := os.WriteFile(cnf, []byte(login), 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(cnf)
	dir := filepath.Join(work, "binlogs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	first := logs[0]["Log_name"]
	cmd := exec.CommandContext(ctx, filepath.Join(h.Paths.BinDir, "mysqlbinlog"), "--defaults-extra-file="+cnf,
		"--read-from-remote-source=BINLOG-DUMP-GTIDS", "--exclude-gtids="+have, "--raw", "--to-last-log",
		"--result-file="+dir+string(filepath.Separator), first)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("mysqlbinlog from %s: %v: %s", addr, err, redact(lastLines(string(out), 10), pw))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if _, ok := binlogSeq(e.Name()); ok && !e.IsDir() {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Slice(files, func(a, b int) bool {
		x, _ := binlogSeq(filepath.Base(files[a]))
		y, _ := binlogSeq(filepath.Base(files[b]))
		return x < y
	})
	if len(files) == 0 {
		return nil, fmt.Errorf("mysqlbinlog wrote no binlog file from %s", addr)
	}
	return files, nil
}
