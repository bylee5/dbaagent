package store

import (
	"os"
	"testing"
)

// Every table and column of the metaDB has a comment (migration 0023): a new table or column
// gets its comment in its own migration.
func TestMySQLComments(t *testing.T) {
	dsn := os.Getenv("DBA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("DBA_TEST_MYSQL_DSN not set")
	}
	m := newTestMySQL(t, dsn)
	rows, err := m.db.Query(`SELECT t.table_name, t.table_comment, c.column_name, c.column_comment
		FROM information_schema.tables t JOIN information_schema.columns c USING (table_schema, table_name)
		WHERE t.table_schema = DATABASE() AND t.table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables, cols := map[string]bool{}, 0
	for rows.Next() {
		var tbl, tc, col, cc string
		if err := rows.Scan(&tbl, &tc, &col, &cc); err != nil {
			t.Fatal(err)
		}
		if tbl == "agents" && tc != "등록된 agent(DB 서버). 서버마다 1행" { // stored as UTF-8, read back as written
			t.Fatalf("agents comment %q", tc)
		}
		if tc == "" && !tables[tbl] {
			t.Errorf("table %s has no comment", tbl)
		}
		if cc == "" {
			t.Errorf("column %s.%s has no comment", tbl, col)
		}
		tables[tbl] = true
		cols++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d tables, %d columns", len(tables), cols)
}
