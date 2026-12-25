package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/masking"
	"github.com/bylee5/dbaagent/internal/api"
)

// Mask applies masking rules after a restore (docs/masking.md 4): one UPDATE per column, not
// written to the binary log. A table that was not restored is skipped; a column that does not
// fit its rule fails the job.
func (e *Engine) Mask(ctx context.Context, rules []api.MaskRule, salt string, prog func(string)) ([]api.MaskedColumn, error) {
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_log_bin = 0"); err != nil {
		return nil, err
	}
	var out []api.MaskedColumn
	for _, r := range rules {
		var c masking.Column
		var nullable string
		var maxLen sql.NullInt64
		err := conn.QueryRowContext(ctx, `SELECT LOWER(DATA_TYPE), IS_NULLABLE, CHARACTER_MAXIMUM_LENGTH FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?`, r.DB, r.Table, r.Column).Scan(&c.Type, &nullable, &maxLen)
		if errors.Is(err, sql.ErrNoRows) {
			var n int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`,
				r.DB, r.Table).Scan(&n); err != nil {
				return out, err
			}
			if n == 0 {
				out = append(out, api.MaskedColumn{Rule: r.String(), Skipped: "table not restored"})
				continue
			}
			return out, fmt.Errorf("%s: the table has no column %s", r, r.Column)
		}
		if err != nil {
			return out, err
		}
		c.Nullable = nullable == "YES"
		if maxLen.Valid && maxLen.Int64 < 1<<20 {
			c.MaxLen = int(maxLen.Int64)
		}
		expr, args, err := masking.MySQLDialect.SetExpr(r, c, salt)
		if err != nil {
			return out, err
		}
		q := fmt.Sprintf("UPDATE %s.%s SET %s = %s WHERE %s IS NOT NULL", quoteIdent(r.DB), quoteIdent(r.Table), quoteIdent(r.Column), expr, quoteIdent(r.Column))
		prog("masking " + r.String())
		res, err := conn.ExecContext(ctx, q, args...)
		if err != nil {
			return out, fmt.Errorf("%s: %w", r, err)
		}
		n, _ := res.RowsAffected()
		out = append(out, api.MaskedColumn{Rule: r.String(), Rows: n})
	}
	return out, nil
}

// quoteIdent quotes a checked identifier (api.ValidateMaskRules allows no backtick).
func quoteIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
