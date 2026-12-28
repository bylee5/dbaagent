package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/bylee5/dbaagent/internal/api"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// MySQL is the production Store on the controller's metadata DB (DESIGN 2.1, 4).
type MySQL struct{ db *sql.DB }

var _ Store = (*MySQL)(nil)

// OpenMySQL connects, waits for the server and applies pending migrations.
func OpenMySQL(ctx context.Context, dsn string) (*MySQL, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("metadata DB: %w", err)
	}
	m := &MySQL{db: db}
	// The caller's deadline covers connecting only. A migration cut off between its DDL
	// (which commits at once) and its schema_migrations row would fail on every later start,
	// so migrations run to the end however slow the server is.
	if err := m.migrate(context.WithoutCancel(ctx)); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return m, nil
}

// Close closes the connection pool.
func (m *MySQL) Close() error { return m.db.Close() }

// Health pings the server and reads the last applied migration.
func (m *MySQL) Health(ctx context.Context) (string, error) {
	var v sql.NullInt64
	if err := m.db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&v); err != nil {
		return "", err
	}
	return fmt.Sprintf("%04d", v.Int64), nil
}

// migrate applies migrations/NNNN_*.sql in order, once each, under a named lock so that
// two controllers starting together do not race.
func (m *MySQL) migrate(ctx context.Context) error {
	conn, err := m.db.Conn(ctx) // GET_LOCK is per session
	if err != nil {
		return err
	}
	defer conn.Close()
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('dba_controller_migrate', 60)").Scan(&got); err != nil {
		return err
	}
	if got.Int64 != 1 {
		return errors.New("could not get the migration lock")
	}
	defer conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK('dba_controller_migrate')")

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT NOT NULL PRIMARY KEY, name VARCHAR(255) NOT NULL, applied_at DATETIME(6) NOT NULL
	) ENGINE=InnoDB`); err != nil {
		return err
	}
	applied := map[int]bool{}
	rows, err := conn.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()

	files, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, f := range files {
		name := strings.TrimPrefix(f, "migrations/")
		v, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("%s: name must start with a number", name)
		}
		if applied[v] {
			continue
		}
		body, err := migrationFS.ReadFile(f)
		if err != nil {
			return err
		}
		// DDL commits implicitly in MySQL, so a migration is not atomic: keep each statement
		// idempotent-safe and small. A failed migration stops startup with the statement shown.
		for _, stmt := range splitSQL(string(body)) {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %w\n%s", name, err, stmt)
			}
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations VALUES (?, ?, ?)", v, name, now()); err != nil {
			return err
		}
	}
	return nil
}

// splitSQL splits on ';' at line ends and drops comment-only chunks.
// Migrations must not contain ';' inside string literals at the end of a line.
func splitSQL(s string) []string {
	var out []string
	for _, chunk := range strings.Split(s, ";\n") {
		var keep []string
		for _, line := range strings.Split(chunk, "\n") {
			if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "--") {
				keep = append(keep, line)
			}
		}
		if stmt := strings.TrimSuffix(strings.TrimSpace(strings.Join(keep, "\n")), ";"); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// ---------- value helpers ----------

// DATETIME(6) keeps microseconds; store UTC truncated so values round-trip exactly.
func ut(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func now() time.Time { return ut(time.Now()) }

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ut(*t)
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return []byte(b)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func zeroTime(n sql.NullTime) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return n.Time
}

func nullZero(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ut(t)
}

func ptrTime(n sql.NullTime) *time.Time {
	if !n.Valid {
		return nil
	}
	t := n.Time
	return &t
}

// mapErr turns MySQL errors into store errors.
func mapErr(err error) error {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1062: // duplicate key
			return fmt.Errorf("%w: %s", ErrConflict, me.Message)
		case 1452: // foreign key: parent row missing
			return fmt.Errorf("%w: %s", ErrNotFound, me.Message)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// tx runs fn in a READ COMMITTED transaction and retries it on deadlock or lock-wait timeout.
// READ COMMITTED avoids gap locks, so concurrent claims of the same agent do not deadlock
// on the (agent_id, state) range; the conditional UPDATEs keep every change race-free.
func (m *MySQL) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	const attempts = 5
	for i := 1; ; i++ {
		err := m.tx1(ctx, fn)
		if err == nil || i == attempts || !retryable(err) {
			return err
		}
		select {
		case <-time.After(time.Duration(i*i) * 10 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *MySQL) tx1(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := m.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func retryable(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205) // deadlock, lock wait timeout
}

// ---------- tokens ----------

func (m *MySQL) CreateEnrollToken(ctx context.Context, t EnrollToken) error {
	_, err := m.db.ExecContext(ctx,
		`INSERT INTO enroll_tokens (hash, hostname, env, created_by, created_at, expires_at) VALUES (?,?,?,?,?,?)`,
		t.Hash, t.Hostname, t.Env, t.CreatedBy, ut(t.CreatedAt), ut(t.ExpiresAt))
	return mapErr(err)
}

func (m *MySQL) ConsumeEnrollToken(ctx context.Context, hash string, at time.Time) (EnrollToken, error) {
	var t EnrollToken
	err := m.tx(ctx, func(tx *sql.Tx) error {
		// single conditional UPDATE: two agents racing with one token cannot both win
		res, err := tx.ExecContext(ctx,
			`UPDATE enroll_tokens SET used_at = ? WHERE hash = ? AND used_at IS NULL AND expires_at > ?`,
			ut(at), hash, ut(at))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrTokenInval
		}
		var used sql.NullTime
		err = tx.QueryRowContext(ctx,
			`SELECT hash, hostname, env, created_by, created_at, expires_at, used_at FROM enroll_tokens WHERE hash = ?`, hash).
			Scan(&t.Hash, &t.Hostname, &t.Env, &t.CreatedBy, &t.CreatedAt, &t.ExpiresAt, &used)
		t.UsedAt = ptrTime(used)
		return err
	})
	return t, err
}

// ---------- agents ----------

const agentCols = `id, hostname, env, os, arch, agent_version, cert_serial, cert_not_after,
	pending_serial, pending_not_after, enrolled_at, last_seen, offline_since`

// agentSelect adds the columns UpsertAgent never writes.
const agentSelect = agentCols + `, inventory, inventory_at, address, maint_window, auto_upgrade`

type scanner interface{ Scan(...any) error }

func scanAgent(s scanner) (api.Agent, error) {
	var a api.Agent
	var seen, notAfter, pendNotAfter, offline, invAt sql.NullTime
	var inv []byte
	err := s.Scan(&a.ID, &a.Hostname, &a.Env, &a.OS, &a.Arch, &a.AgentVersion, &a.CertSerial, &notAfter,
		&a.PendingSerial, &pendNotAfter, &a.EnrolledAt, &seen, &offline, &inv, &invAt, &a.Address, &a.MaintWindow, &a.AutoUpgrade)
	if err == nil && len(inv) > 0 {
		a.Inventory = &api.Inventory{}
		if jerr := json.Unmarshal(inv, a.Inventory); jerr != nil {
			a.Inventory = nil
		}
		a.InventoryAt = ptrTime(invAt)
	}
	a.OfflineSince = ptrTime(offline)
	a.LastSeen, a.CertNotAfter, a.PendingNotAfter = zeroTime(seen), zeroTime(notAfter), zeroTime(pendNotAfter)
	return a, mapErr(err)
}

func (m *MySQL) UpsertAgent(ctx context.Context, a api.Agent) error {
	return m.tx(ctx, func(tx *sql.Tx) error {
		var other string
		err := tx.QueryRowContext(ctx, `SELECT id FROM agents WHERE hostname = ? FOR UPDATE`, a.Hostname).Scan(&other)
		switch {
		case err == nil && other != a.ID:
			return fmt.Errorf("%w: hostname %s already registered as %s", ErrConflict, a.Hostname, other)
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agents (`+agentCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON DUPLICATE KEY UPDATE hostname=VALUES(hostname), env=VALUES(env), os=VALUES(os), arch=VALUES(arch),
			  agent_version=VALUES(agent_version), cert_serial=VALUES(cert_serial), cert_not_after=VALUES(cert_not_after),
			  pending_serial=VALUES(pending_serial), pending_not_after=VALUES(pending_not_after),
			  enrolled_at=VALUES(enrolled_at), last_seen=VALUES(last_seen), offline_since=VALUES(offline_since)`,
			a.ID, a.Hostname, a.Env, a.OS, a.Arch, a.AgentVersion, a.CertSerial, nullZero(a.CertNotAfter),
			a.PendingSerial, nullZero(a.PendingNotAfter), ut(a.EnrolledAt), nullZero(a.LastSeen), nullTime(a.OfflineSince))
		return mapErr(err)
	})
}

func (m *MySQL) GetAgent(ctx context.Context, id string) (api.Agent, error) {
	return scanAgent(m.db.QueryRowContext(ctx, `SELECT `+agentSelect+` FROM agents WHERE id = ?`, id))
}

func (m *MySQL) GetAgentByHostname(ctx context.Context, hostname string) (api.Agent, error) {
	return scanAgent(m.db.QueryRowContext(ctx, `SELECT `+agentSelect+` FROM agents WHERE hostname = ?`, hostname))
}

func (m *MySQL) ListAgents(ctx context.Context) ([]api.Agent, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+agentSelect+` FROM agents ORDER BY hostname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Agent{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (m *MySQL) TouchAgent(ctx context.Context, id string, hb api.HeartbeatRequest, at time.Time) (*time.Time, error) {
	var was *time.Time
	err := m.tx(ctx, func(tx *sql.Tx) error {
		var off sql.NullTime
		if err := tx.QueryRowContext(ctx, `SELECT offline_since FROM agents WHERE id=? FOR UPDATE`, id).Scan(&off); err != nil {
			return mapErr(err)
		}
		was = ptrTime(off)
		_, err := tx.ExecContext(ctx, `UPDATE agents SET last_seen=?, agent_version=?, os=?, arch=?, offline_since=NULL,
			address=IF(?='', address, ?) WHERE id=?`,
			ut(at), hb.AgentVersion, hb.OS, hb.Arch, hb.Address, hb.Address, id)
		return err
	})
	return was, err
}

func (m *MySQL) SetInventory(ctx context.Context, id string, inv api.Inventory, at time.Time) error {
	b, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	res, err := m.db.ExecContext(ctx, `UPDATE agents SET inventory=?, inventory_at=? WHERE id=?`, b, ut(at), id)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var one int
		if err := m.db.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id=?`, id).Scan(&one); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

func (m *MySQL) MarkAgentOffline(ctx context.Context, id string, cutoff, at time.Time) (bool, error) {
	res, err := m.db.ExecContext(ctx, `UPDATE agents SET offline_since=?
		WHERE id=? AND offline_since IS NULL AND COALESCE(last_seen, enrolled_at) < ?`, ut(at), id, ut(cutoff))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if _, err := m.GetAgent(ctx, id); err != nil {
			return false, err
		}
	}
	return n > 0, nil
}

func (m *MySQL) ExpireJobs(ctx context.Context, now time.Time) ([]api.Job, error) {
	var out []api.Job
	err := m.tx(ctx, func(tx *sql.Tx) error {
		out = nil
		at := ut(now)
		rows, err := tx.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE state=? AND not_after IS NOT NULL AND not_after < ?
			ORDER BY id FOR UPDATE SKIP LOCKED`, api.JobPending, at)
		if err != nil {
			return err
		}
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range out {
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, message=?, finished_at=? WHERE id=?`,
				api.JobExpired, expiredMsg, at, out[i].ID); err != nil {
				return err
			}
			out[i].State, out[i].Message, out[i].FinishedAt = api.JobExpired, expiredMsg, &at
		}
		return nil
	})
	return out, err
}

func (m *MySQL) SetPendingCert(ctx context.Context, id, cur, serial string, notAfter time.Time) error {
	res, err := m.db.ExecContext(ctx, `UPDATE agents SET pending_serial=?, pending_not_after=? WHERE id=? AND cert_serial=?`,
		serial, ut(notAfter), id, cur)
	if err != nil {
		return mapErr(err)
	}
	return m.agentCondErr(ctx, res, id, "certificate "+cur+" is no longer current")
}

func (m *MySQL) PromoteCert(ctx context.Context, id, serial string) error {
	res, err := m.db.ExecContext(ctx, `UPDATE agents SET cert_serial=pending_serial, cert_not_after=pending_not_after,
		pending_serial='', pending_not_after=NULL WHERE id=? AND pending_serial=? AND pending_serial<>''`, id, serial)
	if err != nil {
		return mapErr(err)
	}
	return m.agentCondErr(ctx, res, id, serial+" is not the pending certificate")
}

// agentCondErr turns "no row matched a conditional update" into ErrNotFound or ErrConflict.
// The DSN sets clientFoundRows, so a matched but unchanged row still counts.
func (m *MySQL) agentCondErr(ctx context.Context, res sql.Result, id, why string) error {
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if _, err := m.GetAgent(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", ErrConflict, why)
}

// ---------- jobs ----------

const jobCols = `id, type, agent_id, hostname, env, params, state, message, result, created_by, created_at,
	not_before, not_after, started_at, finished_at, schedule_id, run_id, change_id, step, after_job`

func scanJob(s scanner) (api.Job, error) {
	var j api.Job
	var params, result []byte
	var msg sql.NullString
	var nb, na, st, fin sql.NullTime
	var schedID, runID, changeID, after sql.NullString
	err := s.Scan(&j.ID, &j.Type, &j.AgentID, &j.Hostname, &j.Env, &params, &j.State, &msg, &result,
		&j.CreatedBy, &j.CreatedAt, &nb, &na, &st, &fin, &schedID, &runID, &changeID, &j.Step, &after)
	if err != nil {
		return j, mapErr(err)
	}
	if len(params) > 0 {
		j.Params = json.RawMessage(params)
	}
	if len(result) > 0 {
		j.Result = json.RawMessage(result)
	}
	j.Message, j.ScheduleID, j.RunID, j.ChangeID, j.After = msg.String, schedID.String, runID.String, changeID.String, after.String
	j.NotBefore, j.NotAfter, j.StartedAt, j.FinishedAt = ptrTime(nb), ptrTime(na), ptrTime(st), ptrTime(fin)
	return j, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertJob(ctx context.Context, db execer, j api.Job) error {
	_, err := db.ExecContext(ctx, `INSERT INTO jobs (`+jobCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.Type, j.AgentID, j.Hostname, j.Env, nullJSON(j.Params), j.State, j.Message, nullJSON(j.Result),
		j.CreatedBy, ut(j.CreatedAt), nullTime(j.NotBefore), nullTime(j.NotAfter), nullTime(j.StartedAt), nullTime(j.FinishedAt),
		nullStr(j.ScheduleID), nullStr(j.RunID), nullStr(j.ChangeID), j.Step, nullStr(j.After))
	return mapErr(err)
}

func (m *MySQL) CreateJob(ctx context.Context, j api.Job) error { return insertJob(ctx, m.db, j) }

func (m *MySQL) GetJob(ctx context.Context, id string) (api.Job, error) {
	return scanJob(m.db.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
}

func (m *MySQL) ListJobs(ctx context.Context, f JobFilter) ([]api.Job, error) {
	q := `SELECT ` + jobCols + ` FROM jobs WHERE 1=1`
	var args []any
	if f.AgentID != "" {
		q += ` AND agent_id = ?`
		args = append(args, f.AgentID)
	}
	if f.State != "" {
		q += ` AND state = ?`
		args = append(args, f.State)
	}
	if f.RunID != "" {
		q += ` AND run_id = ?`
		args = append(args, f.RunID)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ` + strconv.Itoa(f.Limit)
	}
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (m *MySQL) ClaimNextJob(ctx context.Context, agentID string, at time.Time) (*api.Job, error) {
	var claimed *api.Job
	err := m.tx(ctx, func(tx *sql.Tx) error {
		at := ut(at)
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, message=?, finished_at=?
			WHERE agent_id=? AND state=? AND not_after IS NOT NULL AND not_after < ?`,
			api.JobExpired, expiredMsg, at, agentID, api.JobPending, at); err != nil {
			return err
		}
		// SKIP LOCKED: concurrent polls of the same agent never hand out the same job twice
		rows, err := tx.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs
			WHERE agent_id=? AND state=? AND (not_before IS NULL OR not_before <= ?)
			ORDER BY created_at, id LIMIT 20 FOR UPDATE SKIP LOCKED`, agentID, api.JobPending, at)
		if err != nil {
			return err
		}
		var cands []api.Job
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				rows.Close()
				return err
			}
			cands = append(cands, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, j := range cands {
			if j.After != "" {
				var st api.JobState
				err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE id=?`, j.After).Scan(&st)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if wait, why := afterBlocks(st, err == nil, j.After); wait {
					continue
				} else if why != "" {
					if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, message=?, finished_at=? WHERE id=?`,
						api.JobCanceled, why, at, j.ID); err != nil {
						return err
					}
					continue
				}
			}
			if j.RunID != "" {
				// the run row serializes claims of the run's jobs across agents
				var maxp int
				if err := tx.QueryRowContext(ctx, `SELECT max_parallel FROM schedule_runs WHERE id=? FOR UPDATE`, j.RunID).Scan(&maxp); err != nil {
					return mapErr(err)
				}
				var active int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE run_id=? AND state IN (?,?,?,?)`,
					j.RunID, api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck).Scan(&active); err != nil {
					return err
				}
				if active >= maxp {
					continue
				}
			}
			if j.ChangeID != "" {
				// the change row serializes claims and settling of its steps
				var rollout sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT rollout_id FROM changes WHERE id=? FOR UPDATE`, j.ChangeID).Scan(&rollout); err != nil {
					return mapErr(err)
				}
				var before int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE change_id=? AND step<? AND state<>?`,
					j.ChangeID, j.Step, api.JobSucceeded).Scan(&before); err != nil {
					return err
				}
				if before > 0 {
					continue
				}
				if rollout.Valid {
					blocked, err := rolloutBlockedTx(ctx, tx, j.ChangeID, rollout.String)
					if err != nil {
						return err
					}
					if blocked {
						continue
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, started_at=? WHERE id=?`, api.JobAccepted, at, j.ID); err != nil {
				return err
			}
			j.State, j.StartedAt = api.JobAccepted, &at
			claimed = &j
			return nil
		}
		return nil
	})
	return claimed, err
}

func (m *MySQL) UpdateJob(ctx context.Context, id string, u JobUpdate) (api.Job, error) {
	var out api.Job
	err := m.tx(ctx, func(tx *sql.Tx) error {
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id=? FOR UPDATE`, id))
		if err != nil {
			return err
		}
		out = j
		if j.State != u.From {
			return fmt.Errorf("%w: job %s is %s, not %s", ErrConflict, id, j.State, u.From)
		}
		if !api.CanTransition(u.From, u.To) {
			return fmt.Errorf("%w: %s -> %s not allowed", ErrConflict, u.From, u.To)
		}
		j.State = u.To
		if u.Message != "" {
			j.Message = u.Message
		}
		if u.Result != nil {
			j.Result = u.Result
		}
		if u.To.Terminal() {
			t := ut(u.Time)
			j.FinishedAt = &t
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, message=?, result=?, finished_at=? WHERE id=?`,
			j.State, j.Message, nullJSON(j.Result), nullTime(j.FinishedAt), id); err != nil {
			return err
		}
		out = j
		return nil
	})
	return out, err
}

func (m *MySQL) AppendJobEvent(ctx context.Context, id string, e api.JobEvent) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO job_events (job_id, ts, state, message, progress, result) VALUES (?,?,?,?,?,?)`,
		id, ut(e.Time), e.State, e.Message, e.Progress, nullJSON(e.Result))
	return mapErr(err)
}

func (m *MySQL) ListJobEvents(ctx context.Context, id string) ([]api.JobEvent, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT ts, state, message, progress, result FROM job_events WHERE job_id=? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.JobEvent
	for rows.Next() {
		var e api.JobEvent
		var msg sql.NullString
		var res []byte
		if err := rows.Scan(&e.Time, &e.State, &msg, &e.Progress, &res); err != nil {
			return nil, err
		}
		e.Message = msg.String
		if len(res) > 0 {
			e.Result = json.RawMessage(res)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------- roles, audit ----------

func (m *MySQL) ListUserRoles(ctx context.Context, user string) ([]api.UserRole, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT `user`, env, role FROM user_roles WHERE `user`=? ORDER BY CAST(env AS CHAR)", user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.UserRole
	for rows.Next() {
		var r api.UserRole
		if err := rows.Scan(&r.User, &r.Env, &r.Role); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *MySQL) SetUserRole(ctx context.Context, r api.UserRole) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO user_roles (`user`, env, role) VALUES (?,?,?) ON DUPLICATE KEY UPDATE role=VALUES(role)",
		r.User, r.Env, r.Role)
	return mapErr(err)
}

func (m *MySQL) AppendAudit(ctx context.Context, e AuditEntry) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO audit_log (ts, actor, action, target, env, params) VALUES (?,?,?,?,?,?)`,
		ut(e.Time), e.Actor, e.Action, e.Target, e.Env, nullJSON(e.Params))
	return mapErr(err)
}

// ---------- schedules ----------

const schedCols = `id, name, kind, cron_expr, run_at, tz, job_type, params, target, max_parallel, window_ns,
	halt_on_failure, misfire, enabled, created_by, created_at, next_run_at, last_run_at`

func scanSchedule(s scanner) (api.Schedule, error) {
	var sc api.Schedule
	var runAt, next, last sql.NullTime
	var params, target []byte
	var window int64
	err := s.Scan(&sc.ID, &sc.Name, &sc.Kind, &sc.Cron, &runAt, &sc.TZ, &sc.JobType, &params, &target,
		&sc.MaxParallel, &window, &sc.HaltOnFailure, &sc.Misfire, &sc.Enabled, &sc.CreatedBy, &sc.CreatedAt, &next, &last)
	if err != nil {
		return sc, mapErr(err)
	}
	if len(params) > 0 {
		sc.Params = json.RawMessage(params)
	}
	if err := json.Unmarshal(target, &sc.Target); err != nil {
		return sc, fmt.Errorf("schedule %s target: %w", sc.ID, err)
	}
	sc.Window = time.Duration(window)
	sc.RunAt, sc.NextRunAt, sc.LastRunAt = ptrTime(runAt), ptrTime(next), ptrTime(last)
	return sc, nil
}

func (m *MySQL) CreateSchedule(ctx context.Context, sc api.Schedule) error {
	target, err := json.Marshal(sc.Target)
	if err != nil {
		return err
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO schedules (`+schedCols+`, env) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		sc.ID, sc.Name, sc.Kind, sc.Cron, nullTime(sc.RunAt), sc.TZ, sc.JobType, nullJSON(sc.Params), target,
		sc.MaxParallel, int64(sc.Window), sc.HaltOnFailure, sc.Misfire, sc.Enabled, sc.CreatedBy, ut(sc.CreatedAt),
		nullTime(sc.NextRunAt), nullTime(sc.LastRunAt), sc.Target.Env)
	return mapErr(err)
}

func (m *MySQL) GetSchedule(ctx context.Context, key string) (api.Schedule, error) {
	return scanSchedule(m.db.QueryRowContext(ctx, `SELECT `+schedCols+` FROM schedules WHERE id=? OR name=?
		ORDER BY id=? DESC LIMIT 1`, key, key, key))
}

func (m *MySQL) listSchedules(ctx context.Context, where string, args ...any) ([]api.Schedule, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+schedCols+` FROM schedules `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Schedule{}
	for rows.Next() {
		sc, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (m *MySQL) ListSchedules(ctx context.Context) ([]api.Schedule, error) {
	return m.listSchedules(ctx, `ORDER BY name`)
}

func (m *MySQL) DueSchedules(ctx context.Context, now time.Time) ([]api.Schedule, error) {
	return m.listSchedules(ctx, `WHERE enabled AND next_run_at <= ? ORDER BY next_run_at`, ut(now))
}

func (m *MySQL) SetScheduleEnabled(ctx context.Context, id string, enabled bool, next *time.Time) error {
	res, err := m.db.ExecContext(ctx, `UPDATE schedules SET enabled=?, next_run_at=? WHERE id=?`, enabled, nullTime(next), id)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *MySQL) FireSchedule(ctx context.Context, f Fire) error {
	return m.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE schedules SET next_run_at=?, last_run_at=? WHERE id=? AND next_run_at=?`,
			nullTime(f.NewNext), ut(f.Run.FiredAt), f.ScheduleID, ut(f.ExpectedNext))
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM schedules WHERE id=?`, f.ScheduleID).Scan(&one); err != nil {
				return mapErr(err)
			}
			return fmt.Errorf("%w: schedule %s already fired", ErrConflict, f.ScheduleID)
		}
		r := f.Run
		if _, err := tx.ExecContext(ctx, `INSERT INTO schedule_runs (id, schedule_id, run_at, fired_at, status, message,
			max_parallel, halt_on_failure, jobs) VALUES (?,?,?,?,?,?,?,?,?)`,
			r.ID, f.ScheduleID, ut(r.RunAt), ut(r.FiredAt), r.Status, r.Message, r.MaxParallel, r.HaltOnFailure, len(f.Jobs)); err != nil {
			return mapErr(err)
		}
		for _, j := range f.Jobs {
			if err := insertJob(ctx, tx, j); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *MySQL) ListScheduleRuns(ctx context.Context, scheduleID string, limit int) ([]api.ScheduleRun, error) {
	q := `SELECT id, schedule_id, run_at, fired_at, status, message, max_parallel, halt_on_failure, jobs
		FROM schedule_runs WHERE schedule_id=? ORDER BY run_at DESC`
	if limit > 0 {
		q += ` LIMIT ` + strconv.Itoa(limit)
	}
	rows, err := m.db.QueryContext(ctx, q, scheduleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.ScheduleRun{}
	for rows.Next() {
		var r api.ScheduleRun
		var msg sql.NullString
		if err := rows.Scan(&r.ID, &r.ScheduleID, &r.RunAt, &r.FiredAt, &r.Status, &msg, &r.MaxParallel, &r.HaltOnFailure, &r.Jobs); err != nil {
			return nil, err
		}
		r.Message = msg.String
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *MySQL) HaltRun(ctx context.Context, runID, message string, at time.Time) (int, error) {
	var n int64
	err := m.tx(ctx, func(tx *sql.Tx) error {
		var halt bool
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT halt_on_failure, status FROM schedule_runs WHERE id=? FOR UPDATE`, runID).
			Scan(&halt, &status); err != nil {
			return mapErr(err)
		}
		if !halt || status != api.RunStarted {
			n = 0
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE schedule_runs SET status=?, message=? WHERE id=?`, api.RunHalted, message, runID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, message=?, finished_at=? WHERE run_id=? AND state=?`,
			api.JobCanceled, message, ut(at), runID, api.JobPending)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return int(n), err
}

// ---------- secrets ----------

func (m *MySQL) PutSecret(ctx context.Context, agentID, name, createdBy string, at time.Time, seal SealFunc) (int, error) {
	var version int
	err := m.tx(ctx, func(tx *sql.Tx) error {
		// locking the agent row serializes writers of this agent's secrets without gap locks
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id=? FOR UPDATE`, agentID).Scan(&one); err != nil {
			return mapErr(err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM secrets WHERE agent_id=? AND name=?`,
			agentID, name).Scan(&version); err != nil {
			return err
		}
		keyID, w, ct, err := seal(version)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO secrets (agent_id, name, version, key_id, wrapped_dek, ciphertext, created_by, created_at)
			VALUES (?,?,?,?,?,?,?,?)`, agentID, name, version, keyID, w, ct, createdBy, ut(at))
		return mapErr(err)
	})
	return version, err
}

func (m *MySQL) GetSecret(ctx context.Context, agentID, name string, version int) (SecretRecord, error) {
	q := `SELECT agent_id, name, version, key_id, wrapped_dek, ciphertext, created_by, created_at FROM secrets
		WHERE agent_id=? AND name=?`
	args := []any{agentID, name}
	if version > 0 {
		q += ` AND version=?`
		args = append(args, version)
	}
	q += ` ORDER BY version DESC LIMIT 1`
	var r SecretRecord
	err := m.db.QueryRowContext(ctx, q, args...).Scan(&r.AgentID, &r.Name, &r.Version, &r.KeyID, &r.WrappedDEK,
		&r.Ciphertext, &r.CreatedBy, &r.CreatedAt)
	return r, mapErr(err)
}

func (m *MySQL) ListSecrets(ctx context.Context, agentID string) ([]SecretRecord, error) {
	q := `SELECT agent_id, name, version, key_id, created_by, created_at FROM secrets`
	var args []any
	if agentID != "" {
		q += ` WHERE agent_id=?`
		args = append(args, agentID)
	}
	rows, err := m.db.QueryContext(ctx, q+` ORDER BY agent_id, name, version`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SecretRecord{}
	for rows.Next() {
		var r SecretRecord
		if err := rows.Scan(&r.AgentID, &r.Name, &r.Version, &r.KeyID, &r.CreatedBy, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *MySQL) SecretKeyIDs(ctx context.Context) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT key_id FROM secrets UNION SELECT key_id FROM global_secrets
		UNION SELECT totp_key_id FROM web_users WHERE totp_cipher IS NOT NULL ORDER BY key_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (m *MySQL) RewrapSecrets(ctx context.Context, rewrap func(SecretRecord) (string, []byte, error)) (int, error) {
	n := 0
	err := m.tx(ctx, func(tx *sql.Tx) error {
		n = 0
		rows, err := tx.QueryContext(ctx, `SELECT id, agent_id, name, version, key_id, wrapped_dek FROM secrets FOR UPDATE`)
		if err != nil {
			return err
		}
		type row struct {
			id int64
			r  SecretRecord
		}
		var all []row
		for rows.Next() {
			var x row
			if err := rows.Scan(&x.id, &x.r.AgentID, &x.r.Name, &x.r.Version, &x.r.KeyID, &x.r.WrappedDEK); err != nil {
				rows.Close()
				return err
			}
			all = append(all, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range all {
			id, w, err := rewrap(x.r)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE secrets SET key_id=?, wrapped_dek=? WHERE id=?`, id, w, x.id); err != nil {
				return err
			}
			n++
		}
		grows, err := tx.QueryContext(ctx, `SELECT id, name, version, key_id, wrapped_dek FROM global_secrets FOR UPDATE`)
		if err != nil {
			return err
		}
		var globals []row
		for grows.Next() {
			var x row
			if err := grows.Scan(&x.id, &x.r.Name, &x.r.Version, &x.r.KeyID, &x.r.WrappedDEK); err != nil {
				grows.Close()
				return err
			}
			globals = append(globals, x)
		}
		grows.Close()
		if err := grows.Err(); err != nil {
			return err
		}
		for _, x := range globals {
			id, w, err := rewrap(x.r)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE global_secrets SET key_id=?, wrapped_dek=? WHERE id=?`, id, w, x.id); err != nil {
				return err
			}
			n++
		}
		users, err := tx.QueryContext(ctx, "SELECT "+webUserCols+" FROM web_users WHERE totp_cipher IS NOT NULL FOR UPDATE")
		if err != nil {
			return err
		}
		var enrolled []WebUser
		for users.Next() {
			u, err := scanWebUser(users)
			if err != nil {
				users.Close()
				return err
			}
			enrolled = append(enrolled, u)
		}
		users.Close()
		if err := users.Err(); err != nil {
			return err
		}
		for _, u := range enrolled {
			id, w, err := rewrap(TOTPRecord(u))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE web_users SET totp_key_id=?, totp_wrapped=? WHERE `user`=?", id, w, u.User); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

func (m *MySQL) PutGlobalSecret(ctx context.Context, name, createdBy string, at time.Time, seal SealFunc) (int, error) {
	var version int
	err := m.tx(ctx, func(tx *sql.Tx) error {
		// the unique key makes a concurrent writer of the same version fail and retry
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM global_secrets WHERE name=? FOR UPDATE`,
			name).Scan(&version); err != nil {
			return err
		}
		keyID, w, ct, err := seal(version)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO global_secrets (name, version, key_id, wrapped_dek, ciphertext, created_by, created_at)
			VALUES (?,?,?,?,?,?,?)`, name, version, keyID, w, ct, createdBy, ut(at))
		return mapErr(err)
	})
	return version, err
}

func (m *MySQL) GetGlobalSecret(ctx context.Context, name string, version int) (SecretRecord, error) {
	q := `SELECT name, version, key_id, wrapped_dek, ciphertext, created_by, created_at FROM global_secrets WHERE name=?`
	args := []any{name}
	if version > 0 {
		q += ` AND version=?`
		args = append(args, version)
	}
	q += ` ORDER BY version DESC LIMIT 1`
	var r SecretRecord
	err := m.db.QueryRowContext(ctx, q, args...).Scan(&r.Name, &r.Version, &r.KeyID, &r.WrappedDEK, &r.Ciphertext, &r.CreatedBy, &r.CreatedAt)
	return r, mapErr(err)
}

// ---------- backup tool compatibility ----------

func (m *MySQL) ListCompat(ctx context.Context) ([]api.CompatRule, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT server_package, series, tool_repo, tool_package, min_tool_version,
		note, updated_by, updated_at FROM pkg_compat ORDER BY server_package, series`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.CompatRule
	for rows.Next() {
		var r api.CompatRule
		if err := rows.Scan(&r.ServerPackage, &r.Series, &r.ToolRepo, &r.ToolPackage, &r.MinToolVersion,
			&r.Note, &r.UpdatedBy, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *MySQL) PutCompat(ctx context.Context, r api.CompatRule) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO pkg_compat (server_package, series, tool_repo, tool_package,
		min_tool_version, note, updated_by, updated_at) VALUES (?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE tool_repo=VALUES(tool_repo), tool_package=VALUES(tool_package),
		min_tool_version=VALUES(min_tool_version), note=VALUES(note), updated_by=VALUES(updated_by),
		updated_at=VALUES(updated_at)`,
		r.ServerPackage, r.Series, r.ToolRepo, r.ToolPackage, r.MinToolVersion, r.Note, r.UpdatedBy, ut(r.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) DeleteCompat(ctx context.Context, pkg, series string) error {
	res, err := m.db.ExecContext(ctx, "DELETE FROM pkg_compat WHERE server_package=? AND series=?", pkg, series)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- backups ----------

const backupCols = "id, agent_id, status, message, job_id, kind, created_by, deleted_by, manifest, verified_at, deleted_at, recorded_at"

func scanBackup(sc interface{ Scan(...any) error }) (api.Backup, error) {
	var b api.Backup
	var mf []byte
	var verified, deleted sql.NullTime
	if err := sc.Scan(&b.ID, &b.AgentID, &b.Status, &b.Message, &b.JobID, &b.Kind, &b.CreatedBy, &b.DeletedBy, &mf, &verified, &deleted, &b.RecordedAt); err != nil {
		return b, err
	}
	if err := json.Unmarshal(mf, &b.Manifest); err != nil {
		return b, fmt.Errorf("backup %s manifest: %w", b.ID, err)
	}
	b.Manifest.StartedAt, b.Manifest.FinishedAt = b.Manifest.StartedAt.UTC(), b.Manifest.FinishedAt.UTC()
	if verified.Valid {
		t := verified.Time.UTC()
		b.VerifiedAt = &t
	}
	if deleted.Valid {
		t := deleted.Time.UTC()
		b.DeletedAt = &t
	}
	b.RecordedAt = b.RecordedAt.UTC()
	return b, nil
}

func (m *MySQL) PutBackup(ctx context.Context, b api.Backup) error {
	mf, err := json.Marshal(b.Manifest)
	if err != nil {
		return err
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO backups (id, agent_id, hostname, env, engine, status, message, job_id,
		kind, note, created_by, manifest, started_at, recorded_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE agent_id=VALUES(agent_id), hostname=VALUES(hostname), env=VALUES(env),
		engine=VALUES(engine), status=VALUES(status), message=VALUES(message), job_id=VALUES(job_id),
		kind=VALUES(kind), note=VALUES(note), created_by=VALUES(created_by),
		manifest=VALUES(manifest), started_at=VALUES(started_at), recorded_at=VALUES(recorded_at)`,
		b.ID, b.AgentID, b.Manifest.Hostname, string(b.Manifest.Env), b.Manifest.Engine, b.Status, b.Message, b.JobID,
		b.Manifest.KindOf(), truncate(b.Manifest.Note, 500), b.CreatedBy, mf, ut(b.Manifest.StartedAt), ut(b.RecordedAt))
	return mapErr(err)
}

func (m *MySQL) GetBackup(ctx context.Context, id string) (api.Backup, error) {
	b, err := scanBackup(m.db.QueryRowContext(ctx, "SELECT "+backupCols+" FROM backups WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

func (m *MySQL) ListBackups(ctx context.Context, f BackupFilter) ([]api.Backup, error) {
	q := "SELECT " + backupCols + " FROM backups WHERE 1=1"
	var args []any
	for _, c := range []struct{ col, v string }{{"hostname", f.Hostname}, {"env", string(f.Env)}, {"engine", f.Engine}, {"status", f.Status}, {"kind", f.Kind}} {
		if c.v != "" {
			q += " AND " + c.col + "=?"
			args = append(args, c.v)
		}
	}
	q += " ORDER BY started_at DESC, id DESC"
	if f.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", f.Limit)
	}
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.Backup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (m *MySQL) MarkBackupDeleted(ctx context.Context, id string, at time.Time, by string) error {
	return m.oneRow(ctx, "UPDATE backups SET status=?, deleted_at=?, deleted_by=? WHERE id=?", api.BackupDeleted, ut(at), by, id)
}

func (m *MySQL) SetBackupVerified(ctx context.Context, id string, at time.Time) error {
	return m.oneRow(ctx, "UPDATE backups SET verified_at=? WHERE id=?", ut(at), id)
}

// oneRow runs an UPDATE that must match exactly one row (ErrNotFound otherwise).
func (m *MySQL) oneRow(ctx context.Context, q string, args ...any) error {
	res, err := m.db.ExecContext(ctx, q, args...)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- backup policies ----------

const policyCols = "env, hostname, engine, enabled, method, mode, pitr_enabled, cron_expr, tz, threads, keep_daily, keep_weekly, keep_monthly, binlog_days, location, storage, local_path, local_keep, local_max_gb, incr_cron, incr_max, updated_by, updated_at"

func scanPolicy(sc interface{ Scan(...any) error }) (api.BackupPolicy, error) {
	var p api.BackupPolicy
	err := sc.Scan(&p.Env, &p.Hostname, &p.Engine, &p.Enabled, &p.Method, &p.Mode, &p.PITR, &p.Cron, &p.TZ, &p.Threads,
		&p.Retention.Daily, &p.Retention.Weekly, &p.Retention.Monthly, &p.BinlogDays,
		&p.Location, &p.Storage, &p.LocalPath, &p.LocalKeep, &p.LocalMaxGB, &p.IncrCron, &p.IncrMax, &p.UpdatedBy, &p.UpdatedAt)
	p.UpdatedAt = p.UpdatedAt.UTC()
	return p, err
}

func (m *MySQL) PutBackupPolicy(ctx context.Context, p api.BackupPolicy) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO backup_policies ("+policyCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), method=VALUES(method), mode=VALUES(mode),
		pitr_enabled=VALUES(pitr_enabled), cron_expr=VALUES(cron_expr), tz=VALUES(tz),
		threads=VALUES(threads), keep_daily=VALUES(keep_daily), keep_weekly=VALUES(keep_weekly),
		keep_monthly=VALUES(keep_monthly), binlog_days=VALUES(binlog_days), location=VALUES(location),
		storage=VALUES(storage), local_path=VALUES(local_path), local_keep=VALUES(local_keep), local_max_gb=VALUES(local_max_gb),
		incr_cron=VALUES(incr_cron), incr_max=VALUES(incr_max), updated_by=VALUES(updated_by),
		updated_at=VALUES(updated_at)`,
		string(p.Env), p.Hostname, p.Engine, p.Enabled, p.Method, p.Mode, p.PITR, p.Cron, p.TZ, p.Threads,
		p.Retention.Daily, p.Retention.Weekly, p.Retention.Monthly, p.BinlogDays,
		p.Location, p.Storage, p.LocalPath, p.LocalKeep, p.LocalMaxGB, p.IncrCron, p.IncrMax, p.UpdatedBy, ut(p.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetBackupPolicy(ctx context.Context, env api.Env, hostname, engine string) (api.BackupPolicy, error) {
	p, err := scanPolicy(m.db.QueryRowContext(ctx, "SELECT "+policyCols+" FROM backup_policies WHERE env=? AND hostname=? AND engine=?",
		string(env), hostname, engine))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (m *MySQL) ListBackupPolicies(ctx context.Context, env api.Env) ([]api.BackupPolicy, error) {
	q, args := "SELECT "+policyCols+" FROM backup_policies", []any{}
	if env != "" {
		q += " WHERE env=?"
		args = append(args, string(env))
	}
	rows, err := m.db.QueryContext(ctx, q+" ORDER BY env, hostname, engine", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.BackupPolicy
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteBackupPolicy(ctx context.Context, env api.Env, hostname, engine string) error {
	res, err := m.db.ExecContext(ctx, "DELETE FROM backup_policies WHERE env=? AND hostname=? AND engine=?", string(env), hostname, engine)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- storages ----------

const storageCols = "name, bucket, region, endpoint, prefix, sse, kms_key, note, updated_by, updated_at"

func scanStorage(sc interface{ Scan(...any) error }) (api.Storage, error) {
	var st api.Storage
	err := sc.Scan(&st.Name, &st.Bucket, &st.Region, &st.Endpoint, &st.Prefix, &st.SSE, &st.KMSKey, &st.Note, &st.UpdatedBy, &st.UpdatedAt)
	st.UpdatedAt = st.UpdatedAt.UTC()
	return st, err
}

func (m *MySQL) PutStorage(ctx context.Context, st api.Storage) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO storages ("+storageCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE bucket=VALUES(bucket), region=VALUES(region), endpoint=VALUES(endpoint),
		prefix=VALUES(prefix), sse=VALUES(sse), kms_key=VALUES(kms_key), note=VALUES(note),
		updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		st.Name, st.Bucket, st.Region, st.Endpoint, st.Prefix, st.SSE, st.KMSKey, truncate(st.Note, 500), st.UpdatedBy, ut(st.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetStorage(ctx context.Context, name string) (api.Storage, error) {
	st, err := scanStorage(m.db.QueryRowContext(ctx, "SELECT "+storageCols+" FROM storages WHERE name=?", name))
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	return st, err
}

func (m *MySQL) ListStorages(ctx context.Context) ([]api.Storage, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+storageCols+" FROM storages ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.Storage
	for rows.Next() {
		st, err := scanStorage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteStorage(ctx context.Context, name string) error {
	res, err := m.db.ExecContext(ctx, "DELETE FROM storages WHERE name=?", name)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *MySQL) PutStorageUsage(ctx context.Context, day string, rows []api.StorageUsage) error {
	return m.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM storage_usage WHERE day=?", day); err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `INSERT INTO storage_usage (day, target, hostname, engine, env, backups, bytes)
				VALUES (?,?,?,?,?,?,?)`, day, r.Target, r.Hostname, r.Engine, string(r.Env), r.Backups, r.Bytes); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *MySQL) ListStorageUsage(ctx context.Context, since string) ([]api.StorageUsage, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT DATE_FORMAT(day, '%Y-%m-%d'), target, hostname, engine, env, backups, bytes
		FROM storage_usage WHERE day >= ? ORDER BY day, target, hostname, engine`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.StorageUsage
	for rows.Next() {
		var r api.StorageUsage
		if err := rows.Scan(&r.Day, &r.Target, &r.Hostname, &r.Engine, &r.Env, &r.Backups, &r.Bytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
