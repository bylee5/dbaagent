package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Switchover (docs/ha.md 7.1). Each side reaches the other as the replication account over
// TLS: selecting system variables and GTID_SUBSET need no privilege.

var peerAddr = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252}[A-Za-z0-9])?:[0-9]{1,5}$`)

func parseSwitchover(j api.Job, k Opener, what string) (api.SwitchoverParams, string, error) {
	var p api.SwitchoverParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, "", fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMySQL {
		return p, "", fmt.Errorf("engine %q: %s is for mysql", p.Engine, what)
	}
	if !peerAddr.MatchString(p.Peer) {
		return p, "", fmt.Errorf("peer %q is not host:port", p.Peer)
	}
	if p.WaitSeconds <= 0 {
		p.WaitSeconds = 60
	}
	pw, err := openPassword(k, p.Password)
	return p, pw, err
}

// openPeer connects to the other server as the replication account (TLS; the server's own
// certificate is self-signed, so it is not verified, like SOURCE_SSL=1).
func openPeer(ctx context.Context, addr, pw string) (*sql.DB, error) {
	c := gomysql.NewConfig()
	c.User, c.Passwd, c.Net, c.Addr = api.ReplUser, pw, "tcp", addr
	c.TLSConfig, c.Timeout, c.ReadTimeout = "skip-verify", 10*time.Second, 30*time.Second
	db, err := sql.Open("mysql", c.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s as %s: %s", addr, api.ReplUser, redact(err.Error(), pw))
	}
	return db, nil
}

// setReadOnly sets read_only and super_read_only now and in my.cnf.
func (e *Engine) setReadOnly(ctx context.Context, db *sql.DB, on bool, jobID string) error {
	v := "OFF"
	stmts := []string{"SET GLOBAL super_read_only = OFF", "SET GLOBAL read_only = OFF"}
	if on {
		v = "ON"
		stmts = []string{"SET GLOBAL super_read_only = ON"} // sets read_only too
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// a long transaction holds read_only back: give up instead of waiting
	if _, err := conn.ExecContext(ctx, "SET SESSION lock_wait_timeout = 10"); err != nil {
		return err
	}
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	orig, err := os.ReadFile(e.Paths.MyCnf)
	if err != nil {
		return err
	}
	cnf, err := EditServer(string(orig), map[string]string{"read_only": v, "super_read_only": v}, nil, "dba-agent switchover "+jobID)
	if err != nil {
		return err
	}
	return writeKeepingOwner(e.Paths.MyCnf, cnf)
}

// SwitchoverDemote stops writes on the source and waits for the replica to catch up; it
// writes again itself when the replica does not.
type SwitchoverDemote struct {
	*Engine
	Key  Opener
	Poll time.Duration
}

func (h SwitchoverDemote) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, pw, err := parseSwitchover(j, h.Key, "switchover_demote")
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
	var uuid string
	if err := peer.QueryRowContext(ctx, "SELECT @@server_uuid").Scan(&uuid); err != nil {
		return err
	}
	reps, err := queryMaps(ctx, db, "SHOW REPLICAS")
	if err != nil {
		return err
	}
	found := false
	for _, r := range reps {
		if r["Replica_UUID"] == uuid {
			found = true
		}
	}
	if !found || len(reps) != 1 {
		return fmt.Errorf("%s must be this server's only replica (%d replicas, it is one: %v)", p.Peer, len(reps), found)
	}
	return nil
}

func (h SwitchoverDemote) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, pw, err := parseSwitchover(j, h.Key, "switchover_demote")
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
	var res api.SwitchoverResult
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }

	prog("stopping writes: super_read_only = ON", 0.1)
	if err := h.setReadOnly(ctx, db, true, j.ID); err != nil {
		// nothing to wait for; read_only may be half set
		_ = h.setReadOnly(context.WithoutCancel(ctx), db, false, j.ID)
		res.Reverted = true
		return result(), err
	}
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&res.GTID); err != nil {
		_ = h.setReadOnly(context.WithoutCancel(ctx), db, false, j.ID)
		res.Reverted = true
		return result(), err
	}
	prog("waiting for "+p.Peer+" to apply "+res.GTID, 0.3)
	poll := h.Poll
	if poll <= 0 {
		poll = time.Second
	}
	deadline := time.Now().Add(time.Duration(p.WaitSeconds) * time.Second)
	for {
		var ok int
		err := peer.QueryRowContext(ctx, "SELECT GTID_SUBSET(?, @@GLOBAL.gtid_executed)", res.GTID).Scan(&ok)
		if err == nil && ok == 1 {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			why := fmt.Sprintf("%s did not apply the source's transactions within %ds", p.Peer, p.WaitSeconds)
			if err != nil {
				why += ": " + redact(err.Error(), pw)
			}
			if rerr := h.setReadOnly(context.WithoutCancel(ctx), db, false, j.ID); rerr != nil {
				return result(), fmt.Errorf("%s; writing again failed too, set super_read_only=OFF and read_only=OFF by hand: %w", why, rerr)
			}
			res.Reverted = true
			return result(), errors.New(why + "; this server writes again")
		}
		time.Sleep(poll)
	}
	return result(), nil
}

func (h SwitchoverDemote) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// SwitchoverPromote makes the caught-up replica the source.
type SwitchoverPromote struct {
	*Engine
	Key Opener
}

func (h SwitchoverPromote) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, _, err := parseSwitchover(j, h.Key, "switchover_promote")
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
	r, err := readReplication(ctx, db)
	if err != nil {
		return err
	}
	host, port, _ := net.SplitHostPort(p.Peer)
	if r.Role != api.RoleReplica || (r.Source != p.Peer && r.Source != net.JoinHostPort(host, port)) {
		return fmt.Errorf("this server does not replicate from %s (role %s, source %s)", p.Peer, r.Role, r.Source)
	}
	return nil
}

func (h SwitchoverPromote) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, pw, err := parseSwitchover(j, h.Key, "switchover_promote")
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
	var res api.SwitchoverResult
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }
	var sro int
	if err := peer.QueryRowContext(ctx, "SELECT @@GLOBAL.super_read_only, @@GLOBAL.gtid_executed").Scan(&sro, &res.GTID); err != nil {
		return result(), err
	}
	if sro != 1 {
		return result(), fmt.Errorf("%s still takes writes (super_read_only is off): not promoting", p.Peer)
	}
	prog("applying the source's transactions "+res.GTID, 0.2)
	var waited sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT WAIT_FOR_EXECUTED_GTID_SET(?, ?)", res.GTID, p.WaitSeconds).Scan(&waited); err != nil {
		return result(), err
	}
	if !waited.Valid || waited.Int64 != 0 {
		return result(), fmt.Errorf("this server did not apply %s within %ds", res.GTID, p.WaitSeconds)
	}
	if _, err := db.ExecContext(ctx, "STOP REPLICA"); err != nil {
		return result(), err
	}
	// from here there is no way back: the old source is not written to again
	prog("leaving replication and taking writes", 0.6)
	if _, err := db.ExecContext(ctx, "RESET REPLICA ALL"); err != nil {
		return result(), err
	}
	res.Promoted = true
	if err := h.setReadOnly(ctx, db, false, j.ID); err != nil {
		return result(), fmt.Errorf("promoted, but: %w", err)
	}
	return result(), nil
}

func (h SwitchoverPromote) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// SwitchoverRevert lets the old source write again after a failed promote, only while the
// replica is still read only.
type SwitchoverRevert struct {
	*Engine
	Key Opener
}

func (h SwitchoverRevert) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	_, _, err := parseSwitchover(j, h.Key, "switchover_revert")
	return err
}

func (h SwitchoverRevert) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, pw, err := parseSwitchover(j, h.Key, "switchover_revert")
	if err != nil {
		return nil, err
	}
	peer, err := openPeer(ctx, p.Peer, pw)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot tell whether it was promoted, so this server stays read only", err)
	}
	defer peer.Close()
	var ro int
	if err := peer.QueryRowContext(ctx, "SELECT @@GLOBAL.read_only").Scan(&ro); err != nil {
		return nil, err
	}
	if ro != 1 {
		return nil, fmt.Errorf("%s takes writes: this server stays read only (no two writable sources)", p.Peer)
	}
	db, err := h.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := h.setReadOnly(ctx, db, false, j.ID); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(api.SwitchoverResult{Reverted: true})
	return b, nil
}

func (h SwitchoverRevert) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
