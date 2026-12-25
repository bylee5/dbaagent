package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Replica setup (docs/ha.md 6): repl_account on the source, then a restore of the source's
// backup on the replica, then replica_start there. The controller orders the three jobs and
// hands each the replication password sealed to that agent's job key.

// Opener decrypts a secret sealed to the agent's job key.
type Opener interface {
	Open(armored string) ([]byte, error)
}

var replPassword = regexp.MustCompile(`^[A-Za-z0-9]{24,64}$`)

func openPassword(k Opener, sealed string) (string, error) {
	if k == nil {
		return "", errors.New("this agent has no job key")
	}
	b, err := k.Open(sealed)
	if err != nil {
		return "", fmt.Errorf("replication password: %w", err)
	}
	pw := string(b)
	if !replPassword.MatchString(pw) {
		return "", errors.New("replication password: not 24 to 64 letters and digits")
	}
	return pw, nil
}

// needGTID checks what replication with auto-position needs: GTIDs and the binary log.
func needGTID(ctx context.Context, e *Engine) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	var gtid string
	var logBin int
	if err := db.QueryRowContext(ctx, "SELECT @@gtid_mode, @@log_bin").Scan(&gtid, &logBin); err != nil {
		return fmt.Errorf("mysqld: %w", err)
	}
	if gtid != "ON" || logBin != 1 {
		return fmt.Errorf("replication needs gtid_mode=ON and the binary log (gtid_mode=%s, log_bin=%d)", gtid, logBin)
	}
	return nil
}

// ReplAccount creates or resets the replication account on the source.
type ReplAccount struct {
	*Engine
	Key Opener
}

func (h ReplAccount) parse(j api.Job) (api.ReplAccountParams, string, error) {
	var p api.ReplAccountParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, "", fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMySQL {
		return p, "", fmt.Errorf("engine %q: repl_account is for mysql", p.Engine)
	}
	pw, err := openPassword(h.Key, p.Password)
	return p, pw, err
}

func (h ReplAccount) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	if _, _, err := h.parse(j); err != nil {
		return err
	}
	if !h.managed() {
		return errors.New("MySQL is not managed by the agent on this host")
	}
	return needGTID(ctx, h.Engine)
}

func (h ReplAccount) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, pw, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	db, err := h.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	acct := "'" + api.ReplUser + "'@'%'"
	prog("creating "+acct+" for "+p.Replica, 0.3)
	// written to the binary log on purpose: a replica that is promoted has the account too
	for _, q := range []string{
		"CREATE USER IF NOT EXISTS " + acct + " IDENTIFIED BY '" + pw + "' REQUIRE SSL",
		"ALTER USER " + acct + " IDENTIFIED BY '" + pw + "' REQUIRE SSL",
		"GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO " + acct,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return nil, errors.New(redact(err.Error(), pw))
		}
	}
	b, _ := json.Marshal(map[string]string{"account": api.ReplUser + "@%"})
	return b, nil
}

func (h ReplAccount) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// ReplicaStart points the restored replica at its source and starts replication.
type ReplicaStart struct {
	*Engine
	Key Opener
	// Wait bounds the wait for both replication threads to run (default 2m).
	Wait time.Duration
}

var replHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252}[A-Za-z0-9])?$`)

func (h ReplicaStart) parse(j api.Job) (api.ReplicaStartParams, string, error) {
	var p api.ReplicaStartParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, "", fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMySQL {
		return p, "", fmt.Errorf("engine %q: replica_start is for mysql", p.Engine)
	}
	if !replHost.MatchString(p.SourceHost) {
		return p, "", fmt.Errorf("source_host %q is not a host name", p.SourceHost)
	}
	if p.SourcePort <= 0 || p.SourcePort > 65535 {
		return p, "", fmt.Errorf("source_port %d", p.SourcePort)
	}
	pw, err := openPassword(h.Key, p.Password)
	return p, pw, err
}

// ReplicaServerID is the server_id a replica takes: from its host name, never 0 or 1 (the
// package's my.cnf gives every server 1).
func ReplicaServerID(host string) uint32 {
	id := crc32.ChecksumIEEE([]byte(host)) % 4000000000
	if id < 2 {
		id += 2
	}
	return id
}

func (h ReplicaStart) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	if _, _, err := h.parse(j); err != nil {
		return err
	}
	if !h.managed() {
		return errors.New("MySQL is not managed by the agent on this host")
	}
	return needGTID(ctx, h.Engine)
}

func (h ReplicaStart) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, pw, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	host, _ := os.Hostname()
	res := api.ReplicaStartResult{ServerID: ReplicaServerID(host)}

	// my.cnf: this server's own id, read only (a replica takes writes only from its source), and
	// report_host so that the source's SHOW REPLICAS names it (from the next start)
	prog("setting server_id and super_read_only in "+h.Paths.MyCnf, 0.1)
	orig, err := os.ReadFile(h.Paths.MyCnf)
	if err != nil {
		return nil, err
	}
	cnf, err := EditServer(string(orig), map[string]string{"server_id": strconv.FormatUint(uint64(res.ServerID), 10),
		"read_only": "ON", "super_read_only": "ON", "report_host": host}, nil, "dba-agent replica_start "+j.ID)
	if err != nil {
		return nil, err
	}
	if err := writeKeepingOwner(h.Paths.MyCnf, cnf); err != nil {
		return nil, err
	}

	db, err := h.open()
	if err != nil {
		return nil, err
	}
	defer func() { db.Close() }()
	if err := db.QueryRowContext(ctx, "SELECT @@server_uuid").Scan(&res.ServerUUID); err != nil {
		return nil, err
	}
	if p.SourceUUID != "" && res.ServerUUID == p.SourceUUID {
		// a physical restore copied the source's auto.cnf: a new one on the next start
		prog("making a new server_uuid (the restore copied the source's)", 0.2)
		db.Close()
		opts, err := h.serverOptions()
		if err != nil {
			return nil, err
		}
		if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
			return nil, err
		}
		if err := os.Remove(filepath.Join(opts["datadir"], "auto.cnf")); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err := h.Sys.Control(ctx, "start", Unit); err != nil {
			return nil, err
		}
		if err := h.waitAlive(ctx, opts["socket"], opts["log_error"]); err != nil {
			return nil, err
		}
		if db, err = h.open(); err != nil {
			return nil, err
		}
		if err := db.QueryRowContext(ctx, "SELECT @@server_uuid").Scan(&res.ServerUUID); err != nil {
			return nil, err
		}
		res.NewUUID = true
	}

	prog(fmt.Sprintf("replicating from %s:%d", p.SourceHost, p.SourcePort), 0.4)
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }
	for _, q := range []string{
		fmt.Sprintf("SET GLOBAL server_id = %d", res.ServerID),
		"SET GLOBAL super_read_only = ON",
		"STOP REPLICA",
		"RESET REPLICA ALL",
		// CHANGE REPLICATION SOURCE takes no placeholders; host and password are checked above
		fmt.Sprintf("CHANGE REPLICATION SOURCE TO SOURCE_HOST='%s', SOURCE_PORT=%d, SOURCE_USER='%s', SOURCE_PASSWORD='%s', "+
			"SOURCE_AUTO_POSITION=1, SOURCE_SSL=1, GET_SOURCE_PUBLIC_KEY=1, SOURCE_CONNECT_RETRY=10",
			p.SourceHost, p.SourcePort, api.ReplUser, pw),
		"START REPLICA",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return result(), errors.New(redact(err.Error(), pw))
		}
	}

	wait := h.Wait
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		r, err := readReplication(ctx, db)
		if err != nil {
			return result(), err
		}
		res.IO, res.SQL = r.IO, r.SQL
		if r.LagSeconds >= 0 {
			lag := r.LagSeconds
			res.LagSeconds = &lag
		}
		if r.IO == "Yes" && r.SQL == "Yes" {
			return result(), nil
		}
		if time.Now().After(deadline) || (r.Error != "" && r.IO != "Connecting") {
			msg := fmt.Sprintf("replication from %s:%d is not running (IO %s, SQL %s)", p.SourceHost, p.SourcePort, r.IO, r.SQL)
			if r.Error != "" {
				msg += ": " + redact(r.Error, pw)
			}
			return result(), errors.New(msg + "; the replica stays configured: fix the cause and START REPLICA, or RESET REPLICA ALL")
		}
		select {
		case <-ctx.Done():
			return result(), ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (h ReplicaStart) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
