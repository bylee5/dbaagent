package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/masking"
	"github.com/bylee5/dbaagent/internal/api"
)

// Mask applies masking rules after a restore (docs/masking.md 8): one UPDATE per column as
// dba_agent. A database or table that was not restored is skipped; a column that does not
// fit its rule fails the job. Table is schema.table (dbo when no schema); names are checked
// by api.ValidateMaskRules and quoted with [].
func (e *Engine) Mask(ctx context.Context, rules []api.MaskRule, salt string, prog func(string)) ([]api.MaskedColumn, error) {
	master, err := e.Open(ctx, "master")
	if err != nil {
		return nil, err
	}
	defer master.Close()
	q := masking.MSSQLDialect.Quote
	var out []api.MaskedColumn
	for _, r := range rules {
		schema, table, ok := strings.Cut(r.Table, ".")
		if !ok {
			schema, table = "dbo", r.Table
		}
		skip := func(why string) { out = append(out, api.MaskedColumn{Rule: r.String(), Skipped: why}) }
		var n int
		if err := master.QueryRowContext(ctx, "SELECT COUNT(*) FROM sys.databases WHERE name = @p1", r.DB).Scan(&n); err != nil {
			return out, err
		}
		if n == 0 {
			skip("database not restored")
			continue
		}
		var c masking.Column
		var nullable string
		var maxLen sql.NullInt64
		err := master.QueryRowContext(ctx, fmt.Sprintf(`SELECT LOWER(DATA_TYPE), IS_NULLABLE, CHARACTER_MAXIMUM_LENGTH
FROM %s.INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = @p1 AND TABLE_NAME = @p2 AND COLUMN_NAME = @p3`, q(r.DB)),
			schema, table, r.Column).Scan(&c.Type, &nullable, &maxLen)
		if errors.Is(err, sql.ErrNoRows) {
			if err := master.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.INFORMATION_SCHEMA.TABLES
WHERE TABLE_SCHEMA = @p1 AND TABLE_NAME = @p2`, q(r.DB)), schema, table).Scan(&n); err != nil {
				return out, err
			}
			if n == 0 {
				skip("table not restored")
				continue
			}
			return out, fmt.Errorf("%s: the table has no column %s", r, r.Column)
		}
		if err != nil {
			return out, err
		}
		c.Nullable = nullable == "YES"
		if maxLen.Valid && maxLen.Int64 > 0 && maxLen.Int64 < 1<<20 { // -1 is (max)
			c.MaxLen = int(maxLen.Int64)
		}
		expr, _, err := masking.MSSQLDialect.SetExpr(r, c, salt)
		if err != nil {
			return out, err
		}
		col := q(r.Column)
		prog("masking " + r.String())
		res, err := master.ExecContext(ctx, fmt.Sprintf("UPDATE %s.%s.%s SET %s = %s WHERE %s IS NOT NULL",
			q(r.DB), q(schema), q(table), col, expr, col))
		if err != nil {
			return out, fmt.Errorf("%s: %w", r, err)
		}
		rows, _ := res.RowsAffected()
		out = append(out, api.MaskedColumn{Rule: r.String(), Rows: rows})
	}
	return out, nil
}
