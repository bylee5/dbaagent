package postgresql

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/masking"
	"github.com/bylee5/dbaagent/internal/api"
)

// Mask applies masking rules after a restore (docs/masking.md 4): one UPDATE per column as
// dba_agent. A database or table that was not restored is skipped; a column that does not
// fit its rule fails the job. Names are checked by api.ValidateMaskRules (letters, digits,
// _ and $), so they go into the SQL as they are.
func (e *Engine) Mask(ctx context.Context, rules []api.MaskRule, salt string, prog func(string)) ([]api.MaskedColumn, error) {
	port, err := e.port()
	if err != nil {
		return nil, err
	}
	var out []api.MaskedColumn
	for _, r := range rules {
		schema, table, ok := strings.Cut(r.Table, ".")
		if !ok {
			schema, table = "public", r.Table
		}
		skip := func(why string) { out = append(out, api.MaskedColumn{Rule: r.String(), Skipped: why}) }
		n, err := e.psql(ctx, port, "postgres", "SELECT count(*) FROM pg_database WHERE datname = '"+r.DB+"'")
		if err != nil {
			return out, err
		}
		if n == "0" {
			skip("database not restored")
			continue
		}
		info, err := e.psql(ctx, port, r.DB, fmt.Sprintf(`SELECT data_type, is_nullable, coalesce(character_maximum_length, 0)
FROM information_schema.columns WHERE table_schema = '%s' AND table_name = '%s' AND column_name = '%s'`, schema, table, r.Column))
		if err != nil {
			return out, err
		}
		if info == "" {
			t, err := e.psql(ctx, port, r.DB, fmt.Sprintf("SELECT count(*) FROM information_schema.tables WHERE table_schema = '%s' AND table_name = '%s'", schema, table))
			if err != nil {
				return out, err
			}
			if t == "0" {
				skip("table not restored")
				continue
			}
			return out, fmt.Errorf("%s: the table has no column %s", r, r.Column)
		}
		f := strings.Split(info, "|")
		if len(f) != 3 {
			return out, fmt.Errorf("%s: column info %q", r, info)
		}
		c := masking.Column{Type: f[0], Nullable: f[1] == "YES"}
		c.MaxLen, _ = strconv.Atoi(f[2])
		expr, _, err := masking.PostgresDialect.SetExpr(r, c, salt)
		if err != nil {
			return out, err
		}
		col := `"` + r.Column + `"`
		prog("masking " + r.String())
		rows, err := e.psql(ctx, port, r.DB, fmt.Sprintf(`WITH u AS (UPDATE "%s"."%s" SET %s = %s WHERE %s IS NOT NULL RETURNING 1) SELECT count(*) FROM u`,
			schema, table, col, expr, col))
		if err != nil {
			return out, fmt.Errorf("%s: %w", r, err)
		}
		changed, _ := strconv.ParseInt(rows, 10, 64)
		out = append(out, api.MaskedColumn{Rule: r.String(), Rows: changed})
	}
	return out, nil
}
