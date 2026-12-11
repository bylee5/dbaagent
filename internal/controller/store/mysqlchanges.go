package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

const changeCols = `id, agent_id, hostname, env, created_by, created_at, start_mode, not_before, not_after,
	state, message, finished_at, items, steps, rollout_id`

func scanChange(s scanner) (api.Change, error) {
	var c api.Change
	var msg sql.NullString
	var fin sql.NullTime
	var items, steps []byte
	var rollout sql.NullString
	err := s.Scan(&c.ID, &c.AgentID, &c.Hostname, &c.Env, &c.CreatedBy, &c.CreatedAt, &c.When, &c.NotBefore, &c.NotAfter,
		&c.State, &msg, &fin, &items, &steps, &rollout)
	if err != nil {
		return c, mapErr(err)
	}
	c.Message, c.FinishedAt, c.RolloutID = msg.String, ptrTime(fin), rollout.String
	if err := json.Unmarshal(items, &c.Items); err != nil {
		return c, fmt.Errorf("change %s items: %w", c.ID, err)
	}
	if err := json.Unmarshal(steps, &c.Steps); err != nil {
		return c, fmt.Errorf("change %s steps: %w", c.ID, err)
	}
	return c, nil
}

func (m *MySQL) CreateChange(ctx context.Context, c api.Change, jobs []api.Job) error {
	return m.tx(ctx, func(tx *sql.Tx) error { return createChangeTx(ctx, tx, c, jobs) })
}

func createChangeTx(ctx context.Context, tx *sql.Tx, c api.Change, jobs []api.Job) error {
	items, err := json.Marshal(c.Items)
	if err != nil {
		return err
	}
	steps, err := json.Marshal(c.Steps)
	if err != nil {
		return err
	}
	// the agent row serializes "one unfinished change per server"
	var one int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id=? FOR UPDATE`, c.AgentID).Scan(&one); err != nil {
		return mapErr(err)
	}
	var other string
	err = tx.QueryRowContext(ctx, `SELECT id FROM changes WHERE agent_id=? AND state IN (?,?) LIMIT 1`,
		c.AgentID, api.ChangePending, api.ChangeRunning).Scan(&other)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s has change %s that is not done", ErrConflict, c.Hostname, other)
	case err != sql.ErrNoRows:
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO changes (`+changeCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.AgentID, c.Hostname, c.Env, c.CreatedBy, ut(c.CreatedAt), c.When, ut(c.NotBefore), ut(c.NotAfter),
		c.State, nullStr(c.Message), nullTime(c.FinishedAt), items, steps, nullStr(c.RolloutID)); err != nil {
		return mapErr(err)
	}
	for _, j := range jobs {
		j.ChangeID = c.ID
		if err := insertJob(ctx, tx, j); err != nil {
			return err
		}
	}
	return nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func changeJobs(ctx context.Context, q querier, id string) ([]api.Job, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE change_id=? ORDER BY step`, id)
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

func (m *MySQL) GetChange(ctx context.Context, id string) (api.Change, error) {
	c, err := scanChange(m.db.QueryRowContext(ctx, `SELECT `+changeCols+` FROM changes WHERE id=?`, id))
	if err != nil {
		return c, err
	}
	c.Jobs, err = changeJobs(ctx, m.db, id)
	return c, err
}

func (m *MySQL) ListChanges(ctx context.Context, f ChangeFilter) ([]api.Change, error) {
	q := `SELECT ` + changeCols + ` FROM changes WHERE 1=1`
	var args []any
	if f.AgentID != "" {
		q += ` AND agent_id=?`
		args = append(args, f.AgentID)
	}
	if f.Active {
		q += ` AND state IN (?,?)`
		args = append(args, api.ChangePending, api.ChangeRunning)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ` + strconv.Itoa(f.Limit)
	}
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []api.Change
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Jobs, err = changeJobs(ctx, m.db, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// endChange locks the change, and unless it is done lets decide pick its new state; it
// cancels the PENDING jobs when asked to.
func (m *MySQL) endChange(ctx context.Context, id string, at time.Time,
	decide func(jobs []api.Job) (state, msg string, cancel bool, jobMsg string)) (api.Change, int, error) {
	var n int64
	err := m.tx(ctx, func(tx *sql.Tx) error {
		n = 0
		c, err := scanChange(tx.QueryRowContext(ctx, `SELECT `+changeCols+` FROM changes WHERE id=? FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if api.ChangeDone(c.State) {
			return nil
		}
		jobs, err := changeJobs(ctx, tx, id)
		if err != nil {
			return err
		}
		state, msg, cancel, jobMsg := decide(jobs)
		if cancel {
			res, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, message=?, finished_at=? WHERE change_id=? AND state=?`,
				api.JobCanceled, jobMsg, ut(at), id, api.JobPending)
			if err != nil {
				return err
			}
			n, _ = res.RowsAffected()
		}
		var fin *time.Time
		if api.ChangeDone(state) {
			t := ut(at)
			fin = &t
		}
		if msg == "" {
			msg = c.Message
		}
		_, err = tx.ExecContext(ctx, `UPDATE changes SET state=?, message=?, finished_at=? WHERE id=?`,
			state, nullStr(msg), nullTime(fin), id)
		return err
	})
	if err != nil {
		return api.Change{}, 0, err
	}
	c, err := m.GetChange(ctx, id)
	return c, int(n), err
}

func (m *MySQL) SettleChange(ctx context.Context, id string, at time.Time) (api.Change, int, error) {
	return m.endChange(ctx, id, at, func(jobs []api.Job) (string, string, bool, string) {
		state, msg, cancel := settle(jobs)
		return state, msg, cancel, stoppedMsg(msg)
	})
}

func (m *MySQL) StopChange(ctx context.Context, id, state, message string, at time.Time) (api.Change, int, error) {
	return m.endChange(ctx, id, at, func([]api.Job) (string, string, bool, string) {
		return state, message, true, message
	})
}

func (m *MySQL) SetMaintWindow(ctx context.Context, agentID, window string) error {
	res, err := m.db.ExecContext(ctx, `UPDATE agents SET maint_window=? WHERE id=?`, window, agentID)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const rolloutCols = `id, program, action, version, repo, start_mode, max_parallel, continue_on_failure, no_env_order,
	state, message, created_by, created_at, finished_at, excluded`

func scanRollout(s scanner) (api.Rollout, error) {
	var r api.Rollout
	var msg sql.NullString
	var fin sql.NullTime
	var excl []byte
	err := s.Scan(&r.ID, &r.Program, &r.Action, &r.Version, &r.Repo, &r.When, &r.MaxParallel, &r.ContinueOnFailure,
		&r.NoEnvOrder, &r.State, &msg, &r.CreatedBy, &r.CreatedAt, &fin, &excl)
	if err != nil {
		return r, mapErr(err)
	}
	r.Message, r.FinishedAt = msg.String, ptrTime(fin)
	if len(excl) > 0 && string(excl) != "null" {
		if err := json.Unmarshal(excl, &r.Excluded); err != nil {
			return r, fmt.Errorf("rollout %s excluded: %w", r.ID, err)
		}
	}
	return r, nil
}

func (m *MySQL) CreateRollout(ctx context.Context, r api.Rollout, changes []api.Change, jobs [][]api.Job) error {
	var excl []byte
	if len(r.Excluded) > 0 {
		var err error
		if excl, err = json.Marshal(r.Excluded); err != nil {
			return err
		}
	}
	return m.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rollouts (`+rolloutCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, r.Program, r.Action, r.Version, r.Repo, r.When, r.MaxParallel, r.ContinueOnFailure, r.NoEnvOrder,
			r.State, nullStr(r.Message), r.CreatedBy, ut(r.CreatedAt), nullTime(r.FinishedAt), excl); err != nil {
			return mapErr(err)
		}
		seen := map[string]bool{}
		for i, c := range changes {
			if seen[c.AgentID] {
				return fmt.Errorf("%w: %s twice in the rollout", ErrConflict, c.Hostname)
			}
			seen[c.AgentID] = true
			c.RolloutID = r.ID
			if err := createChangeTx(ctx, tx, c, jobs[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// rolloutChanges returns the rollout's changes with their jobs, in run order.
func (m *MySQL) rolloutChanges(ctx context.Context, id string) ([]api.Change, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+changeCols+` FROM changes WHERE rollout_id=?`, id)
	if err != nil {
		return nil, err
	}
	var out []api.Change
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Jobs, err = changeJobs(ctx, m.db, out[i].ID); err != nil {
			return nil, err
		}
	}
	sortRolloutChanges(out)
	return out, nil
}

func (m *MySQL) GetRollout(ctx context.Context, id string) (api.Rollout, error) {
	r, err := scanRollout(m.db.QueryRowContext(ctx, `SELECT `+rolloutCols+` FROM rollouts WHERE id=?`, id))
	if err != nil {
		return r, err
	}
	r.Changes, err = m.rolloutChanges(ctx, id)
	return r, err
}

func (m *MySQL) ListRollouts(ctx context.Context, f RolloutFilter) ([]api.Rollout, error) {
	q := `SELECT ` + rolloutCols + ` FROM rollouts WHERE 1=1`
	var args []any
	if f.Active {
		q += ` AND state=?`
		args = append(args, api.RolloutRunning)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ` + strconv.Itoa(f.Limit)
	}
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []api.Rollout
	for rows.Next() {
		r, err := scanRollout(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Changes, err = m.rolloutChanges(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (m *MySQL) EndRollout(ctx context.Context, id, state, message string, at time.Time) (api.Rollout, error) {
	err := m.tx(ctx, func(tx *sql.Tx) error {
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM rollouts WHERE id=? FOR UPDATE`, id).Scan(&cur); err != nil {
			return mapErr(err)
		}
		if api.RolloutDone(cur) {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE rollouts SET state=?, message=?, finished_at=? WHERE id=?`,
			state, nullStr(message), ut(at), id)
		return err
	})
	if err != nil {
		return api.Rollout{}, err
	}
	return m.GetRollout(ctx, id)
}

// rolloutBlockedTx applies the rollout rule to a step of change changeID. The caller holds
// the change row; this locks the rollout row, which serializes the claims of its changes.
func rolloutBlockedTx(ctx context.Context, tx *sql.Tx, changeID, rolloutID string) (bool, error) {
	var maxp int
	var noOrder bool
	if err := tx.QueryRowContext(ctx, `SELECT max_parallel, no_env_order FROM rollouts WHERE id=? FOR UPDATE`, rolloutID).
		Scan(&maxp, &noOrder); err != nil {
		return false, mapErr(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.env, c.state,
		SUM(j.state<>?), SUM(j.state NOT IN (?,?,?,?,?))
		FROM changes c JOIN jobs j ON j.change_id=c.id WHERE c.rollout_id=? GROUP BY c.id, c.env, c.state`,
		api.JobPending, api.JobSucceeded, api.JobFailed, api.JobRolledBack, api.JobExpired, api.JobCanceled,
		rolloutID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var all []rolloutChange
	var self rolloutChange
	for rows.Next() {
		var rc rolloutChange
		var state string
		var started, open int
		if err := rows.Scan(&rc.ID, &rc.Env, &state, &started, &open); err != nil {
			return false, err
		}
		rc.Started, rc.Done = started > 0, api.ChangeDone(state) || open == 0
		if rc.ID == changeID {
			self = rc
		}
		all = append(all, rc)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return rolloutBlocks(self, maxp, !noOrder, all), nil
}

func (m *MySQL) SetAutoUpgrade(ctx context.Context, agentID, mode string) error {
	res, err := m.db.ExecContext(ctx, `UPDATE agents SET auto_upgrade=? WHERE id=?`, mode, agentID)
	if err != nil {
		return mapErr(err)
	}
	return oneRow(res)
}

func (m *MySQL) ListEnvAutoUpgrade(ctx context.Context) ([]api.EnvAutoUpgrade, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT env, enabled, updated_by, updated_at FROM env_auto_upgrade ORDER BY env`)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []api.EnvAutoUpgrade{}
	for rows.Next() {
		var e api.EnvAutoUpgrade
		if err := rows.Scan(&e.Env, &e.Enabled, &e.UpdatedBy, &e.UpdatedAt); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, e)
	}
	return out, mapErr(rows.Err())
}

func (m *MySQL) SetEnvAutoUpgrade(ctx context.Context, e api.EnvAutoUpgrade) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO env_auto_upgrade (env, enabled, updated_by, updated_at) VALUES (?,?,?,?)
		ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		e.Env, e.Enabled, e.UpdatedBy, ut(e.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) ListRecommendations(ctx context.Context) ([]api.Recommendation, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT program, repo, version, set_by, set_at, halted_at, halt_reason
		FROM package_recommend ORDER BY program, repo`)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []api.Recommendation{}
	for rows.Next() {
		var r api.Recommendation
		var halted sql.NullTime
		var reason sql.NullString
		if err := rows.Scan(&r.Program, &r.Repo, &r.Version, &r.SetBy, &r.SetAt, &halted, &reason); err != nil {
			return nil, mapErr(err)
		}
		r.HaltedAt, r.HaltReason = ptrTime(halted), reason.String
		out = append(out, r)
	}
	return out, mapErr(rows.Err())
}

func (m *MySQL) PutRecommendation(ctx context.Context, r api.Recommendation) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO package_recommend (program, repo, version, set_by, set_at, halted_at, halt_reason)
		VALUES (?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE version=VALUES(version), set_by=VALUES(set_by), set_at=VALUES(set_at),
		  halted_at=VALUES(halted_at), halt_reason=VALUES(halt_reason)`,
		r.Program, r.Repo, r.Version, r.SetBy, ut(r.SetAt), nullTime(r.HaltedAt), nullStr(r.HaltReason))
	return mapErr(err)
}

func (m *MySQL) DeleteRecommendation(ctx context.Context, program, repo string) error {
	res, err := m.db.ExecContext(ctx, `DELETE FROM package_recommend WHERE program=? AND repo=?`, program, repo)
	if err != nil {
		return mapErr(err)
	}
	return oneRow(res)
}

func (m *MySQL) HaltRecommendation(ctx context.Context, program, repo, version, reason string, at time.Time) (bool, error) {
	res, err := m.db.ExecContext(ctx, `UPDATE package_recommend SET halted_at=?, halt_reason=?
		WHERE program=? AND repo=? AND version=? AND halted_at IS NULL`, ut(at), reason, program, repo, version)
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	return n == 1, mapErr(err)
}

// oneRow is ErrNotFound when the statement matched no row (the DSN sets clientFoundRows).
func oneRow(res sql.Result) error {
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
