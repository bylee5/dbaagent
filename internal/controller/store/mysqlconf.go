package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- conf backup (docs/conf-backup-redesign.md) ----------

const confPolicyCols = "hostname, env, enabled, interval_min, keep_days, keep_min, notify, off_packages, extra_paths, extra_keys, file_rules, location, storage, local_path, local_keep, local_max_mb, updated_by, updated_at"

func scanConfPolicy(sc scanner) (api.ConfPolicy, error) {
	var p api.ConfPolicy
	var off, paths, keys, rules sql.NullString
	err := sc.Scan(&p.Hostname, &p.Env, &p.Enabled, &p.IntervalMin, &p.KeepDays, &p.KeepMin, &p.Notify, &off, &paths, &keys, &rules,
		&p.Location, &p.Storage, &p.LocalPath, &p.LocalKeep, &p.LocalMaxMB, &p.UpdatedBy, &p.UpdatedAt)
	p.UpdatedAt = p.UpdatedAt.UTC()
	p.Off, p.ExtraPaths, p.ExtraKeys = strList(off), strList(paths), strList(keys)
	if rules.Valid && rules.String != "" {
		_ = json.Unmarshal([]byte(rules.String), &p.Files)
	}
	if len(p.Files) == 0 {
		p.Files = nil
	}
	return p, err
}

// rulesStr keeps the file rules as a JSON array; none is NULL.
func rulesStr(rs []api.ConfFileRule) any {
	if len(rs) == 0 {
		return nil
	}
	b, _ := json.Marshal(rs)
	return string(b)
}

// strList and listStr keep a string list as a JSON array; an empty list is NULL.
func strList(v sql.NullString) []string {
	var out []string
	if v.Valid && v.String != "" {
		_ = json.Unmarshal([]byte(v.String), &out)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func listStr(xs []string) any {
	if len(xs) == 0 {
		return nil
	}
	b, _ := json.Marshal(xs)
	return string(b)
}

func (m *MySQL) PutConfPolicy(ctx context.Context, p api.ConfPolicy) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO conf_policies ("+confPolicyCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE env=VALUES(env), enabled=VALUES(enabled), interval_min=VALUES(interval_min),
		keep_days=VALUES(keep_days), keep_min=VALUES(keep_min), notify=VALUES(notify), off_packages=VALUES(off_packages),
		extra_paths=VALUES(extra_paths), extra_keys=VALUES(extra_keys), file_rules=VALUES(file_rules),
		location=VALUES(location), storage=VALUES(storage), local_path=VALUES(local_path), local_keep=VALUES(local_keep), local_max_mb=VALUES(local_max_mb),
		updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		p.Hostname, string(p.Env), p.Enabled, p.IntervalMin, p.KeepDays, p.KeepMin, p.Notify,
		listStr(p.Off), listStr(p.ExtraPaths), listStr(p.ExtraKeys), rulesStr(p.Files),
		p.LocationOf(), p.Storage, p.LocalPath, p.LocalKeep, p.LocalMaxMB, p.UpdatedBy, ut(p.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetConfPolicy(ctx context.Context, hostname string) (api.ConfPolicy, error) {
	p, err := scanConfPolicy(m.db.QueryRowContext(ctx, "SELECT "+confPolicyCols+" FROM conf_policies WHERE hostname=?", hostname))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (m *MySQL) ListConfPolicies(ctx context.Context) ([]api.ConfPolicy, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+confPolicyCols+" FROM conf_policies ORDER BY env, hostname")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.ConfPolicy
	for rows.Next() {
		p, err := scanConfPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const confCopyCols = "object_key, env, hostname, engine, package, path, kind, set_id, change_kind, job_id, sha256, detected_at, deleted_at, location, storage, local_path, bytes, local_copy"

func scanConfCopy(sc scanner) (api.ConfCopy, error) {
	var c api.ConfCopy
	var del sql.NullTime
	var snap sql.NullString
	err := sc.Scan(&c.Key, &c.Env, &c.Hostname, &c.Engine, &c.Package, &c.Path, &c.Kind, &c.SetID, &c.Change, &c.JobID, &c.SHA256, &c.DetectedAt, &del,
		&c.Location, &c.Storage, &c.LocalPath, &c.Bytes, &snap)
	c.DetectedAt, c.DeletedAt = c.DetectedAt.UTC(), ptrTime(del)
	if snap.Valid && snap.String != "" {
		var s api.ConfigSnapshot
		if json.Unmarshal([]byte(snap.String), &s) == nil {
			c.Snapshot = &s
		}
	}
	return c, err
}

// snapStr keeps a local copy's own content as JSON; none is NULL.
func snapStr(s *api.ConfigSnapshot) any {
	if s == nil {
		return nil
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func locationOr(l string) string {
	if l == "" {
		return api.LocationS3
	}
	return l
}

func (m *MySQL) PutConfCopy(ctx context.Context, c api.ConfCopy) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO conf_copies ("+confCopyCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE env=VALUES(env), hostname=VALUES(hostname), engine=VALUES(engine), package=VALUES(package), path=VALUES(path),
		kind=VALUES(kind), set_id=VALUES(set_id), change_kind=VALUES(change_kind), job_id=VALUES(job_id),
		sha256=VALUES(sha256), detected_at=VALUES(detected_at), deleted_at=VALUES(deleted_at),
		location=VALUES(location), storage=VALUES(storage), local_path=VALUES(local_path), bytes=VALUES(bytes), local_copy=VALUES(local_copy)`,
		c.Key, string(c.Env), c.Hostname, c.Engine, c.Package, c.Path, c.Kind, c.SetID, c.Change, c.JobID, c.SHA256, ut(c.DetectedAt), nullTime(c.DeletedAt),
		locationOr(c.Location), c.Storage, c.LocalPath, c.Bytes, snapStr(c.Snapshot))
	return mapErr(err)
}

func (m *MySQL) ListConfCopies(ctx context.Context, f ConfCopyFilter) ([]api.ConfCopy, error) {
	var where []string
	var args []any
	if f.Hostname != "" {
		where, args = append(where, "hostname=?"), append(args, f.Hostname)
	}
	if f.SetID != "" {
		where, args = append(where, "set_id=?"), append(args, f.SetID)
	}
	if f.Path != "" {
		where, args = append(where, "path=?"), append(args, f.Path)
	}
	if f.Kind != "" {
		where, args = append(where, "kind=?"), append(args, f.Kind)
	}
	if f.Local {
		where = append(where, "location IN ('local','both')")
	}
	if f.Live {
		where = append(where, "deleted_at IS NULL")
	}
	q := "SELECT " + confCopyCols + " FROM conf_copies"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY detected_at DESC, object_key DESC"
	if !f.All {
		q += fmt.Sprintf(" LIMIT %d", limitOf(f.Limit))
	}
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.ConfCopy
	for rows.Next() {
		c, err := scanConfCopy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (m *MySQL) GetConfCopy(ctx context.Context, key string) (api.ConfCopy, error) {
	c, err := scanConfCopy(m.db.QueryRowContext(ctx, "SELECT "+confCopyCols+" FROM conf_copies WHERE object_key=?", key))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

func (m *MySQL) MarkConfCopiesGone(ctx context.Context, keys []string, location string, at time.Time) error {
	other := api.LocationLocal
	if location == api.LocationLocal {
		other = api.LocationS3
	}
	for len(keys) > 0 {
		n := min(len(keys), 500)
		// MySQL assigns left to right: deleted_at and local_copy see the location before it changes
		args := []any{location, ut(at), location, other}
		for _, k := range keys[:n] {
			args = append(args, k)
		}
		q := `UPDATE conf_copies SET deleted_at=IF(location=?, ?, deleted_at),
			local_copy=IF(?='local', NULL, local_copy), location=IF(location='both', ?, location)
			WHERE deleted_at IS NULL AND object_key IN (?` + strings.Repeat(",?", n-1) + ")"
		if _, err := m.db.ExecContext(ctx, q, args...); err != nil {
			return mapErr(err)
		}
		keys = keys[n:]
	}
	return nil
}

func (m *MySQL) MarkConfCopiesDeleted(ctx context.Context, keys []string, at time.Time) error {
	for len(keys) > 0 {
		n := min(len(keys), 500)
		args := []any{ut(at)}
		for _, k := range keys[:n] {
			args = append(args, k)
		}
		q := "UPDATE conf_copies SET deleted_at=? WHERE deleted_at IS NULL AND object_key IN (?" + strings.Repeat(",?", n-1) + ")"
		if _, err := m.db.ExecContext(ctx, q, args...); err != nil {
			return mapErr(err)
		}
		keys = keys[n:]
	}
	return nil
}

const confSetCols = "id, env, hostname, note, job_id, created_by, created_at, deleted_by, deleted_at"

func scanConfSet(sc scanner) (api.ConfSet, error) {
	var cs api.ConfSet
	var del sql.NullTime
	err := sc.Scan(&cs.ID, &cs.Env, &cs.Hostname, &cs.Note, &cs.JobID, &cs.CreatedBy, &cs.CreatedAt, &cs.DeletedBy, &del)
	cs.CreatedAt, cs.DeletedAt = cs.CreatedAt.UTC(), ptrTime(del)
	return cs, err
}

func (m *MySQL) CreateConfSet(ctx context.Context, cs api.ConfSet) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO conf_sets ("+confSetCols+") VALUES (?,?,?,?,?,?,?,?,?)",
		cs.ID, string(cs.Env), cs.Hostname, truncate(cs.Note, 500), cs.JobID, cs.CreatedBy, ut(cs.CreatedAt), cs.DeletedBy, nullTime(cs.DeletedAt))
	return mapErr(err)
}

func (m *MySQL) GetConfSet(ctx context.Context, id string) (api.ConfSet, error) {
	cs, err := scanConfSet(m.db.QueryRowContext(ctx, "SELECT "+confSetCols+" FROM conf_sets WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return cs, ErrNotFound
	}
	return cs, err
}

func (m *MySQL) ListConfSets(ctx context.Context, f ConfSetFilter) ([]api.ConfSet, error) {
	var where []string
	var args []any
	if f.Hostname != "" {
		where, args = append(where, "hostname=?"), append(args, f.Hostname)
	}
	if f.Env != "" {
		where, args = append(where, "env=?"), append(args, string(f.Env))
	}
	if f.Live {
		where = append(where, "deleted_at IS NULL")
	}
	q := "SELECT " + confSetCols + " FROM conf_sets"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT %d", limitOf(f.Limit))
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.ConfSet
	for rows.Next() {
		cs, err := scanConfSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cs)
	}
	return out, rows.Err()
}

func (m *MySQL) MarkConfSetDeleted(ctx context.Context, id, by string, at time.Time) error {
	res, err := m.db.ExecContext(ctx, "UPDATE conf_sets SET deleted_by=?, deleted_at=? WHERE id=? AND deleted_at IS NULL", by, ut(at), id)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := m.GetConfSet(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("%w: file backup %s is deleted already", ErrConflict, id)
	}
	return nil
}
