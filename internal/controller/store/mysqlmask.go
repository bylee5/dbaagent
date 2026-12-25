package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/bylee5/dbaagent/internal/api"
)

const maskSetCols = "name, engine, rules, note, updated_by, updated_at"

func scanMaskSet(sc scanner) (api.MaskSet, error) {
	var s api.MaskSet
	var rules string
	if err := sc.Scan(&s.Name, &s.Engine, &rules, &s.Note, &s.UpdatedBy, &s.UpdatedAt); err != nil {
		return s, err
	}
	s.UpdatedAt = s.UpdatedAt.UTC()
	return s, json.Unmarshal([]byte(rules), &s.Rules)
}

func (m *MySQL) PutMaskSet(ctx context.Context, s api.MaskSet) error {
	rules, err := json.Marshal(s.Rules)
	if err != nil {
		return err
	}
	_, err = m.db.ExecContext(ctx, "INSERT INTO mask_sets ("+maskSetCols+`) VALUES (?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE engine=VALUES(engine), rules=VALUES(rules), note=VALUES(note),
		updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		s.Name, s.Engine, string(rules), s.Note, s.UpdatedBy, ut(s.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetMaskSet(ctx context.Context, name string) (api.MaskSet, error) {
	s, err := scanMaskSet(m.db.QueryRowContext(ctx, "SELECT "+maskSetCols+" FROM mask_sets WHERE name=?", name))
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

func (m *MySQL) ListMaskSets(ctx context.Context) ([]api.MaskSet, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+maskSetCols+" FROM mask_sets ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.MaskSet
	for rows.Next() {
		s, err := scanMaskSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteMaskSet(ctx context.Context, name string) error {
	res, err := m.db.ExecContext(ctx, "DELETE FROM mask_sets WHERE name=?", name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
