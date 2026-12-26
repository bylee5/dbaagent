package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Streaming replication (docs/ha.md 6.4 and 7.7): repl_account on the source, replica_start on
// the standby (a pg_basebackup copy of the source), and the switchover jobs. The controller
// orders the jobs and seals the passwords to each agent's job key.

// Opener decrypts a secret sealed to the agent's job key.
type Opener interface {
	Open(armored string) ([]byte, error)
}

const (
	// replConf is the conf.d file of the replication settings: listen_addresses and
	// max_slot_wal_keep_size, and on a standby primary_conninfo and primary_slot_name.
	replConf = "dba-agent-replication.conf"
	// replPassName is the password file of dba_repl beside postgresql.conf (postgres 0600):
	// primary_conninfo names it, so the password is in no setting.
	replPassName = "dba-agent-repl.pgpass"
	hbaBegin     = "# BEGIN dba-agent replication (docs/ha.md 6.3)"
	hbaEnd       = "# END dba-agent replication"
	// slotKeep bounds the WAL a slot keeps for a standby that went away (only when unset).
	slotKeep = "20GB"
)

var (
	replPasswordRE = regexp.MustCompile(`^[A-Za-z0-9]{24,64}$`)
	peerHostRE     = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252}[A-Za-z0-9])?$`)
	// lookupHost resolves a peer for pg_hba.conf (a variable for tests).
	lookupHost = net.DefaultResolver.LookupHost
)

// SlotName is the physical replication slot a standby on host uses on its source.
func SlotName(host string) string {
	var b strings.Builder
	b.WriteString("dba_")
	for _, r := range strings.ToLower(host) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) > 63 {
		s = s[:63]
	}
	return s
}

func openSealed(k Opener, sealed, what string) ([]byte, error) {
	if k == nil {
		return nil, errors.New("this agent has no job key")
	}
	b, err := k.Open(sealed)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return b, nil
}

func openReplPassword(k Opener, sealed string) (string, error) {
	b, err := openSealed(k, sealed, "replication password")
	if err != nil {
		return "", err
	}
	if !replPasswordRE.Match(b) {
		return "", errors.New("replication password: not 24 to 64 letters and digits")
	}
	return string(b), nil
}

// hbaLines are the pg_hba.conf lines that let dba_repl in from addrs (replication only).
func hbaLines(addrs []string) []string {
	var out []string
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil {
			continue
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		out = append(out, fmt.Sprintf("host    replication     %-15s %-23s scram-sha-256", api.ReplUser, fmt.Sprintf("%s/%d", ip.String(), bits)))
	}
	return out
}

// HBAWith returns pg_hba.conf text with the agent's block holding its old lines and add, at
// the top: pg_hba.conf is first match, so a later reject line does not shadow it.
func HBAWith(text string, add []string) string {
	keep := map[string]bool{}
	var rest []string
	in := false
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		switch {
		case strings.TrimSpace(l) == hbaBegin:
			in = true
		case strings.TrimSpace(l) == hbaEnd:
			in = false
		case in:
			if t := strings.TrimSpace(l); t != "" {
				keep[t] = true
			}
		default:
			rest = append(rest, l)
		}
	}
	for _, l := range add {
		keep[l] = true
	}
	lines := make([]string, 0, len(keep))
	for l := range keep {
		lines = append(lines, l)
	}
	sort.Strings(lines)
	var b strings.Builder
	b.WriteString(hbaBegin + "\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	b.WriteString(hbaEnd + "\n")
	for len(rest) > 0 && strings.TrimSpace(rest[0]) == "" {
		rest = rest[1:]
	}
	if len(rest) > 0 {
		b.WriteString("\n" + strings.Join(rest, "\n") + "\n")
	}
	return b.String()
}

// localOnly reports whether listen_addresses lets no other host connect.
func localOnly(listen string) bool {
	if strings.TrimSpace(listen) == "" {
		return true // the default is localhost
	}
	for _, a := range strings.Split(listen, ",") {
		switch strings.TrimSpace(a) {
		case "localhost", "127.0.0.1", "::1":
		default:
			return false
		}
	}
	return true
}

// ParseLSN reads a WAL location such as 16/B374D848.
func ParseLSN(s string) (uint64, error) {
	hi, lo, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok {
		return 0, fmt.Errorf("LSN %q", s)
	}
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if err := errors.Join(err1, err2); err != nil {
		return 0, fmt.Errorf("LSN %q: %w", s, err)
	}
	return h<<32 | l, nil
}

// controlData reads pg_controldata's cluster state and latest checkpoint location.
func controlData(out string) (state, checkpoint string) {
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Database cluster state":
			state = strings.TrimSpace(v)
		case "Latest checkpoint location":
			checkpoint = strings.TrimSpace(v)
		}
	}
	return state, checkpoint
}

// conninfo quotes a libpq connection string value.
func conninfo(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func (e *Engine) replPassFile() string {
	return filepath.Join(filepath.Dir(e.Paths.Conf), replPassName)
}

func (e *Engine) hbaFile(opts map[string]string) string {
	if v := opts["hba_file"]; v != "" {
		return v
	}
	return filepath.Join(filepath.Dir(e.Paths.Conf), "pg_hba.conf")
}

// writeReplPass writes dba_repl's password file, readable by the server's user only.
func (e *Engine) writeReplPass(pw string) error {
	f := e.replPassFile()
	if err := writePrivate(f, pgpassLine("*", "*", api.ReplUser, pw)); err != nil {
		return err
	}
	uid, gid, err := e.osUser()
	if err != nil {
		return err
	}
	return os.Chown(f, uid, gid)
}

// addHBA lets dba_repl in from host's addresses; it returns them.
func (e *Engine) addHBA(ctx context.Context, opts map[string]string, host string) ([]string, error) {
	addrs, err := lookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving %s for pg_hba.conf: %w", host, err)
	}
	lines := hbaLines(addrs)
	if len(lines) == 0 {
		return nil, fmt.Errorf("%s resolves to no IP address (%v)", host, addrs)
	}
	f := e.hbaFile(opts)
	b, err := os.ReadFile(f)
	if err != nil {
		return nil, err
	}
	if err := writeKeepingOwner(f, HBAWith(string(b), lines)); err != nil {
		return nil, err
	}
	return addrs, nil
}

// setReplConf changes settings in conf.d/dba-agent-replication.conf ("" removes one).
func (e *Engine) setReplConf(set map[string]string, jobID string) error {
	f := filepath.Join(e.Paths.ConfDir, replConf)
	cur := map[string]string{}
	if b, err := os.ReadFile(f); err == nil {
		cur = ParseConf(string(b))
	} else if !os.IsNotExist(err) {
		return err
	}
	for k, v := range set {
		if v == "" {
			delete(cur, k)
		} else {
			cur[k] = v
		}
	}
	keys := make([]string, 0, len(cur))
	for k := range cur {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "# written by dba-agent (%s): streaming replication, docs/ha.md 6.4\n", jobID)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s = %s\n", k, quote(cur[k]))
	}
	return os.WriteFile(f, []byte(b.String()), 0o644)
}

// asOS runs argv as the server's user with env added.
func (e *Engine) asOS(ctx context.Context, env []string, argv ...string) (string, error) {
	full := append([]string{"env", "LC_ALL=C"}, env...)
	full = append(full, argv...)
	if e.AsOSUser != nil {
		return e.AsOSUser(ctx, full, "")
	}
	cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", e.Paths.OSUser, "--"}, full...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%v: %s", err, tail(string(out), 2000))
	}
	return string(out), nil
}

// identify runs IDENTIFY_SYSTEM on host as dba_repl over a replication connection: on a
// standby its xlogpos is what it has received and replayed.
func (e *Engine) identify(ctx context.Context, passfile, host, port string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.bin("psql"), "-X", "-q", "-At", "-w",
		"-d", fmt.Sprintf("host=%s port=%s user=%s dbname=replication replication=true connect_timeout=10", host, port, api.ReplUser),
		"-c", "IDENTIFY_SYSTEM")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PGPASSFILE="+passfile)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("IDENTIFY_SYSTEM on %s:%s as %s: %v: %s", host, port, api.ReplUser, err, strings.TrimSpace(string(out)))
	}
	f := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(f) < 3 {
		return "", fmt.Errorf("IDENTIFY_SYSTEM on %s: %q", host, out)
	}
	return f[2], nil
}

// tempPass writes a root-only password file for dba_repl; the caller removes it.
func (e *Engine) tempPass(pw string) (string, error) {
	f, err := os.CreateTemp(e.TmpDir, "pgpass-repl-*")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(pgpassLine("*", "*", api.ReplUser, pw))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func splitPeer(peer string) (string, string, error) {
	host, port, err := net.SplitHostPort(peer)
	if err != nil || !peerHostRE.MatchString(host) {
		return "", "", fmt.Errorf("peer %q is not host:port", peer)
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		return "", "", fmt.Errorf("peer %q: bad port", peer)
	}
	return host, port, nil
}

// inRecovery reads pg_is_in_recovery() as postgres (peer: works whatever the passwords are).
func (e *Engine) inRecovery(ctx context.Context, opts map[string]string) (bool, error) {
	out, err := e.asPostgres(ctx, opts, "SELECT pg_is_in_recovery()")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "t", nil
}

// waitStreaming waits until the server is a standby whose WAL receiver streams.
func (e *Engine) waitStreaming(ctx context.Context, opts map[string]string, within time.Duration) error {
	deadline := time.Now().Add(within)
	last := ""
	for {
		out, err := e.asPostgres(ctx, opts, "SELECT pg_is_in_recovery(), coalesce((SELECT status FROM pg_stat_wal_receiver LIMIT 1), 'none')")
		if err == nil {
			last = strings.TrimSpace(out)
			if last == "t|streaming" {
				return nil
			}
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not streaming within %s (in recovery|WAL receiver: %s):\n%s", within, last, e.logTail(opts, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// ReplAccount (PostgreSQL) creates or resets dba_repl, lets the replica in through
// pg_hba.conf and makes its physical slot.
type ReplAccount struct {
	*Engine
	Key Opener
}

func (h ReplAccount) parse(j api.Job) (api.ReplAccountParams, string, error) {
	var p api.ReplAccountParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, "", fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EnginePostgreSQL {
		return p, "", fmt.Errorf("engine %q: this repl_account is for postgresql", p.Engine)
	}
	if !peerHostRE.MatchString(p.Replica) {
		return p, "", fmt.Errorf("replica %q is not a host name", p.Replica)
	}
	pw, err := openReplPassword(h.Key, p.Password)
	return p, pw, err
}

// check reads what the source needs: a primary with WAL senders; restart is whether
// listen_addresses must change.
func (h ReplAccount) check(ctx context.Context, p api.ReplAccountParams) (opts map[string]string, restart bool, err error) {
	if !h.Managed() {
		return nil, false, errors.New("PostgreSQL is not installed by the agent here")
	}
	opts, err = h.Settings()
	if err != nil {
		return nil, false, err
	}
	out, err := h.asPostgres(ctx, opts, "SELECT pg_is_in_recovery(), current_setting('wal_level'), current_setting('max_wal_senders'), current_setting('listen_addresses')")
	if err != nil {
		return nil, false, err
	}
	f := strings.Split(strings.TrimSpace(out), "|")
	if len(f) != 4 {
		return nil, false, fmt.Errorf("server settings: %q", out)
	}
	if f[0] == "t" {
		return nil, false, errors.New("this server is a standby: make the replica from its source")
	}
	if f[1] != "replica" && f[1] != "logical" {
		return nil, false, fmt.Errorf("wal_level is %s: streaming replication needs replica", f[1])
	}
	if n, _ := strconv.Atoi(f[2]); n < 2 {
		return nil, false, fmt.Errorf("max_wal_senders is %s: want 2 or more (a restart sets it)", f[2])
	}
	restart = localOnly(f[3])
	if restart && !p.Restart {
		return nil, false, fmt.Errorf("listen_addresses is %q, so the replica cannot connect: run again with --restart (the server restarts once with listen_addresses = '*')", f[3])
	}
	return opts, restart, nil
}

func (h ReplAccount) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, _, err := h.parse(j)
	if err != nil {
		return err
	}
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	_, _, err = h.check(ctx, p)
	return err
}

func (h ReplAccount) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, pw, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	opts, restart, err := h.check(ctx, p)
	if err != nil {
		return nil, err
	}
	res := api.ReplAccountResult{Slot: SlotName(p.Replica)}
	prog("letting "+p.Replica+" in through pg_hba.conf", 0.1)
	if res.Addresses, err = h.addHBA(ctx, opts, p.Replica); err != nil {
		return nil, err
	}
	v, err := ScramVerifier(pw)
	if err != nil {
		return nil, err
	}
	prog(fmt.Sprintf("role %s and slot %s", api.ReplUser, res.Slot), 0.3)
	sql := fmt.Sprintf(`SET log_statement = 'none';
DO $$BEGIN
IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE %[1]s; END IF;
END$$;
ALTER ROLE %[1]s WITH LOGIN REPLICATION NOSUPERUSER PASSWORD %[2]s;
SELECT pg_create_physical_replication_slot(%[3]s) WHERE NOT EXISTS (SELECT FROM pg_replication_slots WHERE slot_name = %[3]s);
`, api.ReplUser, literal(v), literal(res.Slot))
	if _, err := h.asPostgres(ctx, opts, sql); err != nil {
		return nil, errors.New(redact(err.Error(), pw, v))
	}
	if err := h.writeReplPass(pw); err != nil {
		return nil, err
	}
	set := map[string]string{}
	if v := opts["max_slot_wal_keep_size"]; v == "" || v == "-1" {
		set["max_slot_wal_keep_size"] = slotKeep
	}
	if restart {
		set["listen_addresses"] = "*"
	}
	if len(set) > 0 {
		if err := h.setReplConf(set, "repl_account "+j.ID); err != nil {
			return nil, err
		}
	}
	if restart {
		prog("restarting PostgreSQL (listen_addresses = '*')", 0.6)
		if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
			return nil, fmt.Errorf("restart: %w:\n%s", err, h.logTail(opts, 15))
		}
		if err := h.waitReady(ctx, opts); err != nil {
			return nil, err
		}
		res.Restarted = true
	} else if _, err := h.asPostgres(ctx, opts, "SELECT pg_reload_conf()"); err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

func (h ReplAccount) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.ReplAccountParams
	_ = json.Unmarshal(j.Params, &p)
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	slot := SlotName(p.Replica)
	out, err := h.asPostgres(ctx, opts, fmt.Sprintf("SELECT (SELECT rolreplication FROM pg_roles WHERE rolname = %s), (SELECT count(*) FROM pg_replication_slots WHERE slot_name = %s)",
		literal(api.ReplUser), literal(slot)))
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "t|1" {
		return fmt.Errorf("role %s or slot %s missing (%s)", api.ReplUser, slot, out)
	}
	prog("role "+api.ReplUser+" and slot "+slot+" ready", 1)
	return nil
}

// ReplicaStart (PostgreSQL) makes this server a standby of SourceHost: a new copy of the data
// with pg_basebackup, or (Rejoin) the stopped old source of a switchover following the new one.
type ReplicaStart struct {
	*Engine
	Key Opener
}

type replicaStart struct {
	p    api.ReplicaStartParams
	pw   string
	sec  api.RSJoinSecrets
	port string
	self string
}

func (h ReplicaStart) parse(j api.Job) (replicaStart, error) {
	var r replicaStart
	if err := json.Unmarshal(j.Params, &r.p); err != nil {
		return r, fmt.Errorf("params: %w", err)
	}
	p := r.p
	if p.Engine != api.EnginePostgreSQL {
		return r, fmt.Errorf("engine %q: this replica_start is for postgresql", p.Engine)
	}
	if !peerHostRE.MatchString(p.SourceHost) || p.SourcePort <= 0 || p.SourcePort > 65535 {
		return r, fmt.Errorf("source %s:%d is not host:port", p.SourceHost, p.SourcePort)
	}
	if !peerHostRE.MatchString(j.Hostname) {
		return r, fmt.Errorf("job host %q is not a host name", j.Hostname)
	}
	r.self, r.port = j.Hostname, strconv.Itoa(p.SourcePort)
	var err error
	if r.pw, err = openReplPassword(h.Key, p.Password); err != nil {
		return r, err
	}
	if p.Rejoin {
		return r, nil
	}
	b, err := openSealed(h.Key, p.Secrets, "source passwords")
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r.sec); err != nil {
		return r, fmt.Errorf("source passwords: %w", err)
	}
	for _, u := range []string{userAgent, userExporter} {
		if r.sec.Passwords[u] == "" {
			return r, fmt.Errorf("source passwords: no %s", u)
		}
	}
	return r, nil
}

func (h ReplicaStart) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	r, err := h.parse(j)
	if err != nil {
		return err
	}
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	if !h.Managed() {
		return errors.New("PostgreSQL is not installed by the agent here")
	}
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	active, _ := h.Sys.UnitStatus(ctx, Unit)
	if r.p.Rejoin {
		if active {
			if rec, err := h.inRecovery(ctx, opts); err == nil && !rec {
				return errors.New("PostgreSQL runs here as a primary: a rejoin follows the new source only from the stopped old source")
			}
		}
		return nil
	}
	if !active {
		return errors.New("PostgreSQL is not running")
	}
	if rec, err := h.inRecovery(ctx, opts); err != nil {
		return err
	} else if rec {
		return errors.New("PostgreSQL here is already a standby")
	}
	return h.noAppDBs(ctx, opts)
}

func (h ReplicaStart) noAppDBs(ctx context.Context, opts map[string]string) error {
	out, err := h.asPostgres(ctx, opts, "SELECT datname FROM pg_database ORDER BY 1")
	if err != nil {
		return err
	}
	var dbs []string
	for _, d := range strings.Split(out, "\n") {
		if d = strings.TrimSpace(d); d != "" && !systemDBs[d] {
			dbs = append(dbs, d)
		}
	}
	if len(dbs) > 0 {
		return fmt.Errorf("this server has databases (%s): a standby gets the source's data, so drop them or use another server", strings.Join(dbs, ", "))
	}
	return nil
}

// standby writes primary_conninfo, primary_slot_name and standby.signal.
func (h ReplicaStart) standby(r replicaStart, datadir string, listen bool, jobID string) error {
	set := map[string]string{
		"primary_conninfo": fmt.Sprintf("host=%s port=%s user=%s passfile=%s application_name=%s",
			conninfo(r.p.SourceHost), r.port, api.ReplUser, conninfo(h.replPassFile()), conninfo(r.self)),
		"primary_slot_name": SlotName(r.self),
	}
	if listen {
		set["listen_addresses"] = "*"
	}
	if err := h.setReplConf(set, "replica_start "+jobID); err != nil {
		return err
	}
	sig := filepath.Join(datadir, "standby.signal")
	if err := os.WriteFile(sig, nil, 0o600); err != nil {
		return err
	}
	uid, gid, err := h.osUser()
	if err != nil {
		return err
	}
	return os.Chown(sig, uid, gid)
}

func (h ReplicaStart) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	r, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	datadir := opts["data_directory"]
	res := api.ReplicaStartResult{Slot: SlotName(r.self)}
	listen := localOnly(opts["listen_addresses"])

	prog("letting "+r.p.SourceHost+" in through pg_hba.conf (for a later switchover)", 0.02)
	if _, err := h.addHBA(ctx, opts, r.p.SourceHost); err != nil {
		return nil, err
	}
	if err := h.writeReplPass(r.pw); err != nil {
		return nil, err
	}
	if r.p.Rejoin {
		return h.rejoin(ctx, j, r, opts, listen, res, prog)
	}

	// the source answers as dba_repl before anything is replaced
	prog(fmt.Sprintf("connecting to %s:%s as %s", r.p.SourceHost, r.port, api.ReplUser), 0.05)
	if _, err := h.identify(ctx, h.replPassFile(), r.p.SourceHost, r.port); err != nil {
		return nil, fmt.Errorf("%w (nothing was changed)", err)
	}
	if err := h.noAppDBs(ctx, opts); err != nil {
		return nil, err
	}
	prog("stopping PostgreSQL", 0.08)
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return nil, err
	}
	old := datadir + ".before-replica-" + time.Now().UTC().Format("20060102T150405Z")
	switch err := os.Rename(datadir, old); {
	case err == nil:
		res.OldDatadir = old
	case !os.IsNotExist(err):
		return nil, err
	}
	failed := func(cause error) error { return h.putBack(datadir, res.OldDatadir, cause) }
	if err := h.mkdirOwned(datadir, 0o700); err != nil {
		return nil, failed(err)
	}
	prog(fmt.Sprintf("copying %s with pg_basebackup (slot %s)", r.p.SourceHost, res.Slot), 0.1)
	conn := fmt.Sprintf("host=%s port=%s user=%s application_name=%s", r.p.SourceHost, r.port, api.ReplUser, r.self)
	if out, err := h.asOS(ctx, []string{"PGPASSFILE=" + h.replPassFile()}, h.bin("pg_basebackup"), "-d", conn, "-D", datadir,
		"-X", "stream", "-S", res.Slot, "-c", "fast", "-w"); err != nil {
		return nil, failed(fmt.Errorf("pg_basebackup: %w: %s", err, tail(out, 1500)))
	}
	if err := h.standby(r, datadir, listen, j.ID); err != nil {
		return nil, failed(err)
	}
	prog("starting PostgreSQL as a standby", 0.8)
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return nil, failed(fmt.Errorf("%w:\n%s", err, h.logTail(opts, 15)))
	}
	if err := h.waitReady(ctx, opts); err != nil {
		return nil, failed(err)
	}
	if err := h.waitStreaming(ctx, opts, 2*time.Minute); err != nil {
		return nil, failed(err)
	}
	// the standby has the source's roles: the agent and the exporter log in with their passwords
	prog("taking the source's passwords of "+userAgent+" and "+userExporter, 0.9)
	port := opts["port"]
	if err := writePrivate(h.Paths.Secrets, pgpassLine(hostOr(h.Paths.Host), port, userAgent, r.sec.Passwords[userAgent])); err != nil {
		return nil, err
	}
	for _, u := range []string{userAgent, userExporter} {
		if _, err := h.Escrow.PutSecret(ctx, SecretName(u), r.sec.Passwords[u]); err != nil {
			return nil, fmt.Errorf("escrow %s: %w (the file has the source's password; dbactl secret get on the source)", SecretName(u), err)
		}
	}
	if _, err := os.Stat(h.Paths.ExporterEnv); err == nil {
		if err := h.writeExporter(ctx, port, r.sec.Passwords[userExporter]); err != nil {
			return nil, fmt.Errorf("postgres_exporter: %w", err)
		}
	}
	res.IO, res.SQL = "Yes", "Yes"
	return json.Marshal(res)
}

// putBack undoes a copy that failed after the data directory was moved aside.
func (h ReplicaStart) putBack(datadir, old string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	_ = h.Sys.Control(ctx, "stop", Unit)
	_ = h.setReplConf(map[string]string{"primary_conninfo": "", "primary_slot_name": ""}, "replica_start (undone)")
	if old == "" {
		return fmt.Errorf("%w (there was no old data directory; PostgreSQL is stopped)", cause)
	}
	failed := datadir + ".failed-replica-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.Rename(datadir, failed); err != nil {
		return fmt.Errorf("%w (putting the old data back failed: %v; it is in %s, PostgreSQL is stopped)", cause, err, old)
	}
	if err := os.Rename(old, datadir); err != nil {
		return fmt.Errorf("%w (putting the old data back failed: %v; it is in %s, PostgreSQL is stopped)", cause, err, old)
	}
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return fmt.Errorf("%w (the old data is back in %s but PostgreSQL did not start: %v)", cause, datadir, err)
	}
	return fmt.Errorf("%w (the old data is back in %s and PostgreSQL runs on it; the copy is in %s)", cause, datadir, failed)
}

// rejoin starts the old source as a standby of the new one. Its WAL ends at the shutdown
// checkpoint the new source replayed before its promotion, so it follows the new timeline.
func (h ReplicaStart) rejoin(ctx context.Context, j api.Job, r replicaStart, opts map[string]string, listen bool, res api.ReplicaStartResult, prog jobrunner.Progress) (json.RawMessage, error) {
	datadir := opts["data_directory"]
	if active, _ := h.Sys.UnitStatus(ctx, Unit); active {
		prog("stopping PostgreSQL", 0.1)
		if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
			return nil, err
		}
	}
	if err := h.standby(r, datadir, listen, j.ID); err != nil {
		return nil, err
	}
	prog(fmt.Sprintf("starting PostgreSQL as a standby of %s:%s", r.p.SourceHost, r.port), 0.4)
	stop := func(cause error) error {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		_ = h.Sys.Control(c, "stop", Unit)
		return fmt.Errorf("%w (PostgreSQL is stopped on purpose: it must not take writes beside the new source; make it a replica again with dbactl replica setup --engine postgresql, which copies the data anew)", cause)
	}
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return nil, stop(fmt.Errorf("%w:\n%s", err, h.logTail(opts, 15)))
	}
	if err := h.waitReady(ctx, opts); err != nil {
		return nil, stop(err)
	}
	if err := h.waitStreaming(ctx, opts, 2*time.Minute); err != nil {
		return nil, stop(err)
	}
	// the slot the new source used here is no longer needed (it would keep WAL)
	_, _ = h.asPostgres(ctx, opts, fmt.Sprintf("SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = %s",
		literal(SlotName(r.p.SourceHost))))
	res.IO, res.SQL = "Yes", "Yes"
	return json.Marshal(res)
}

func (h ReplicaStart) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	if err := h.waitStreaming(ctx, opts, 30*time.Second); err != nil {
		return err
	}
	if _, err := h.Query(ctx, "SELECT 1"); err != nil {
		return fmt.Errorf("the agent cannot log in as %s: %w", userAgent, err)
	}
	prog("standby streams WAL from its source", 1)
	return nil
}

// Switchover (docs/ha.md 7.7).

func parsePGSwitchover(j api.Job, k Opener, what string, needPW bool) (api.SwitchoverParams, string, string, string, error) {
	var p api.SwitchoverParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, "", "", "", fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EnginePostgreSQL {
		return p, "", "", "", fmt.Errorf("engine %q: this %s is for postgresql", p.Engine, what)
	}
	host, port, err := splitPeer(p.Peer)
	if err != nil {
		return p, "", "", "", err
	}
	if p.WaitSeconds <= 0 {
		p.WaitSeconds = 60
	}
	pw := ""
	if needPW {
		if pw, err = openReplPassword(k, p.Password); err != nil {
			return p, "", "", "", err
		}
	}
	return p, host, port, pw, nil
}

// SwitchoverDemote stops the source cleanly once the standby is close: its WAL senders send
// everything, the shutdown checkpoint too, before they exit. The job then checks on the
// standby (IDENTIFY_SYSTEM) that it has the checkpoint; if not, the source starts again.
type SwitchoverDemote struct {
	*Engine
	Key Opener
}

func (h SwitchoverDemote) lag(ctx context.Context, opts map[string]string, peer string) (int64, error) {
	out, err := h.asPostgres(ctx, opts, fmt.Sprintf(
		"SELECT coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)::bigint, -1) FROM pg_stat_replication WHERE application_name = %s AND state = 'streaming'", literal(peer)))
	if err != nil {
		return 0, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return 0, fmt.Errorf("%s does not stream from this server (pg_stat_replication)", peer)
	}
	return strconv.ParseInt(out, 10, 64)
}

func (h SwitchoverDemote) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	_, host, _, _, err := parsePGSwitchover(j, h.Key, "switchover_demote", true)
	if err != nil {
		return err
	}
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	if rec, err := h.inRecovery(ctx, opts); err != nil {
		return err
	} else if rec {
		return errors.New("this server is a standby, not the source")
	}
	_, err = h.lag(ctx, opts, host)
	return err
}

func (h SwitchoverDemote) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, host, port, pw, err := parsePGSwitchover(j, h.Key, "switchover_demote", true)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	pass, err := h.tempPass(pw)
	if err != nil {
		return nil, err
	}
	defer os.Remove(pass)
	if _, err := h.identify(ctx, pass, host, port); err != nil {
		return nil, fmt.Errorf("%w (nothing was changed)", err)
	}
	// 1: the standby within 16 MB of WAL
	deadline := time.Now().Add(time.Duration(p.WaitSeconds) * time.Second)
	for {
		lag, err := h.lag(ctx, opts, host)
		if err != nil {
			return nil, fmt.Errorf("%w (nothing was changed)", err)
		}
		prog(fmt.Sprintf("%s replays %d bytes behind", host, lag), 0.1)
		if lag >= 0 && lag < 16<<20 {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s is %d bytes behind after %ds (nothing was changed)", host, lag, p.WaitSeconds)
		}
		time.Sleep(time.Second)
	}
	// 2: a checkpoint makes the shutdown quick, then the clean stop
	prog("CHECKPOINT and a clean stop of PostgreSQL", 0.3)
	if _, err := h.asPostgres(ctx, opts, "CHECKPOINT"); err != nil {
		return nil, fmt.Errorf("%w (nothing was changed)", err)
	}
	res := api.SwitchoverResult{}
	back := func(cause error) (json.RawMessage, error) {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := h.Sys.Control(c, "start", Unit); err != nil {
			return nil, fmt.Errorf("%w; starting PostgreSQL again failed: %v", cause, err)
		}
		if err := h.waitReady(c, opts); err != nil {
			return nil, fmt.Errorf("%w; PostgreSQL did not come back: %v", cause, err)
		}
		res.Reverted = true
		raw, _ := json.Marshal(res)
		return raw, fmt.Errorf("%w (PostgreSQL runs here again as the source)", cause)
	}
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return back(fmt.Errorf("stop: %w", err))
	}
	out, err := h.asOS(ctx, nil, h.bin("pg_controldata"), "-D", opts["data_directory"])
	if err != nil {
		return back(fmt.Errorf("pg_controldata: %w", err))
	}
	state, ckpt := controlData(out)
	if state != "shut down" || ckpt == "" {
		return back(fmt.Errorf("after the stop the cluster state is %q (checkpoint %q), not a clean shutdown", state, ckpt))
	}
	res.LSN = ckpt
	want, err := ParseLSN(ckpt)
	if err != nil {
		return back(err)
	}
	// 3: the standby has the shutdown checkpoint record (it starts at ckpt, so more than ckpt)
	last := ""
	for {
		pos, err := h.identify(ctx, pass, host, port)
		got := uint64(0)
		if err == nil {
			got, err = ParseLSN(pos)
		}
		if err == nil {
			last = pos
			prog(fmt.Sprintf("%s has WAL up to %s (shutdown checkpoint %s)", host, pos, ckpt), 0.6)
			if got > want {
				break
			}
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline.Add(30 * time.Second)) {
			return back(fmt.Errorf("%s did not receive the shutdown checkpoint %s (last: %s)", host, ckpt, last))
		}
		time.Sleep(time.Second)
	}
	return json.Marshal(res)
}

func (h SwitchoverDemote) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	if active, _ := h.Sys.UnitStatus(ctx, Unit); active {
		return errors.New("PostgreSQL runs again here")
	}
	prog("old source stopped cleanly; the standby has all its WAL", 1)
	return nil
}

// SwitchoverPromote waits until the standby has replayed everything it received from the
// stopped source, promotes it and makes the slot for the old source.
type SwitchoverPromote struct {
	*Engine
	Key Opener
}

func (h SwitchoverPromote) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if _, _, _, _, err := parsePGSwitchover(j, h.Key, "switchover_promote", false); err != nil {
		return err
	}
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	if rec, err := h.inRecovery(ctx, opts); err != nil {
		return err
	} else if !rec {
		return errors.New("this server is not a standby")
	}
	return nil
}

func (h SwitchoverPromote) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, host, _, _, err := parsePGSwitchover(j, h.Key, "switchover_promote", false)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(time.Duration(p.WaitSeconds) * time.Second)
	for {
		out, err := h.asPostgres(ctx, opts, `SELECT coalesce((SELECT status FROM pg_stat_wal_receiver LIMIT 1), 'none'),
  pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn(), pg_last_wal_replay_lsn() >= pg_last_wal_receive_lsn()`)
		if err != nil {
			return nil, err
		}
		f := strings.Split(strings.TrimSpace(out), "|")
		if len(f) == 4 {
			prog(fmt.Sprintf("WAL receiver %s, received %s, replayed %s", f[0], f[1], f[2]), 0.2)
			if f[0] != "streaming" && f[3] == "t" {
				break
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the standby did not finish the old source's WAL within %ds (%s): not promoted", p.WaitSeconds, out)
		}
		time.Sleep(time.Second)
	}
	prog("pg_promote()", 0.5)
	out, err := h.asPostgres(ctx, opts, "SELECT pg_promote(true, 60)")
	if err != nil || strings.TrimSpace(out) != "t" {
		rec, rerr := h.inRecovery(ctx, opts)
		if rerr != nil {
			return nil, fmt.Errorf("pg_promote: %v %s; reading pg_is_in_recovery(): %v", err, out, rerr)
		}
		if rec {
			return nil, fmt.Errorf("pg_promote: %v %s: not promoted", err, out)
		}
	}
	res := api.SwitchoverResult{Promoted: true}
	raw, _ := json.Marshal(res)
	// the new source: no standby settings, a slot and pg_hba.conf lines for the old source
	if err := h.setReplConf(map[string]string{"primary_conninfo": "", "primary_slot_name": ""}, "switchover_promote "+j.ID); err != nil {
		return raw, err
	}
	if _, err := h.addHBA(ctx, opts, host); err != nil {
		return raw, err
	}
	slot := SlotName(host)
	if v := opts["max_slot_wal_keep_size"]; v == "" || v == "-1" {
		if err := h.setReplConf(map[string]string{"max_slot_wal_keep_size": slotKeep}, "switchover_promote "+j.ID); err != nil {
			return raw, err
		}
	}
	set := fmt.Sprintf("SELECT pg_create_physical_replication_slot(%[1]s) WHERE NOT EXISTS (SELECT FROM pg_replication_slots WHERE slot_name = %[1]s);\nSELECT pg_reload_conf();\n", literal(slot))
	if _, err := h.asPostgres(ctx, opts, set); err != nil {
		return raw, fmt.Errorf("slot %s for %s: %w", slot, host, err)
	}
	return raw, nil
}

func (h SwitchoverPromote) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	if rec, err := h.inRecovery(ctx, opts); err != nil {
		return err
	} else if rec {
		return errors.New("still a standby")
	}
	prog("the new source takes writes", 1)
	return nil
}

// SwitchoverRevert starts the old source again after a promote that did not happen.
type SwitchoverRevert struct {
	*Engine
	Key Opener
}

func (h SwitchoverRevert) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	_, _, _, _, err := parsePGSwitchover(j, h.Key, "switchover_revert", false)
	if err == nil && h.Sys == nil {
		err = errors.New("no service manager on this host")
	}
	return err
}

func (h SwitchoverRevert) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(opts["data_directory"], "standby.signal")); err == nil {
		return nil, errors.New("standby.signal is in the data directory: this server was already made a standby, not reverting")
	}
	prog("starting PostgreSQL as the source again", 0.3)
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return nil, err
	}
	if err := h.waitReady(ctx, opts); err != nil {
		return nil, err
	}
	if rec, err := h.inRecovery(ctx, opts); err != nil {
		return nil, err
	} else if rec {
		return nil, errors.New("PostgreSQL started in recovery")
	}
	return json.Marshal(api.SwitchoverResult{Reverted: true})
}

func (h SwitchoverRevert) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	prog("the old source takes writes again", 1)
	return nil
}
