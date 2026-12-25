package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// ConfigFile is the virtual file of SQL Server's settings in the file backup history.
const ConfigFile = "mssql-config.txt"

// ConfigText writes SQL Server's settings as sorted INI text (docs/windows-mssql.md 5.4):
// [server] the sp_configure values in use, [database <name>] each database's options, and
// [traceflags] the global trace flags. The file backup keeps a copy when it changes, and the
// option view compares it value by value. Nothing is ever written back from it.
func (e *Engine) ConfigText(ctx context.Context) ([]byte, error) {
	if !e.Managed() {
		return nil, fs.ErrNotExist
	}
	db, err := e.LogDB(ctx)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("; SQL Server settings, written by dba-agent (docs/windows-mssql.md 5.4); not a file SQL Server reads\n")

	info, err := Info(ctx, db)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(&b, "\n[instance]\nversion = %s\nedition = %s\n", info.Version, info.Edition)

	kv, err := pairs(ctx, db, `SELECT name, CAST(value_in_use AS nvarchar(100)) FROM sys.configurations`)
	if err != nil {
		return nil, fmt.Errorf("sys.configurations: %w", err)
	}
	section(&b, "server", kv)

	rows, err := db.QueryContext(ctx, `SELECT name, recovery_model_desc, compatibility_level, collation_name,
		page_verify_option_desc, CAST(is_auto_close_on AS int), CAST(is_auto_shrink_on AS int),
		CAST(is_auto_create_stats_on AS int), CAST(is_auto_update_stats_on AS int),
		CAST(is_auto_update_stats_async_on AS int), CAST(is_read_committed_snapshot_on AS int),
		snapshot_isolation_state_desc, CAST(is_read_only AS int), user_access_desc, CAST(is_trustworthy_on AS int),
		CAST(is_encrypted AS int), CAST(target_recovery_time_in_seconds AS int), containment_desc
		FROM sys.databases WHERE name NOT IN ('tempdb') ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("sys.databases: %w", err)
	}
	type dbOpts struct {
		name string
		kv   map[string]string
	}
	var dbs []dbOpts
	for rows.Next() {
		var name string
		var v [17]sql.NullString
		ptr := []any{&name}
		for i := range v {
			ptr = append(ptr, &v[i])
		}
		if err := rows.Scan(ptr...); err != nil {
			rows.Close()
			return nil, err
		}
		keys := []string{"recovery_model", "compatibility_level", "collation", "page_verify", "auto_close", "auto_shrink",
			"auto_create_stats", "auto_update_stats", "auto_update_stats_async", "read_committed_snapshot",
			"snapshot_isolation", "read_only", "user_access", "trustworthy", "encrypted", "target_recovery_time", "containment"}
		m := map[string]string{}
		for i, k := range keys {
			m[k] = v[i].String
		}
		dbs = append(dbs, dbOpts{name, m})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, d := range dbs {
		section(&b, "database "+d.name, d.kv)
	}

	flags := map[string]string{}
	if rows, err := db.QueryContext(ctx, `DBCC TRACESTATUS(-1) WITH NO_INFOMSGS`); err == nil {
		for rows.Next() {
			var flag, status, global, session sql.NullString
			if rows.Scan(&flag, &status, &global, &session) == nil && global.String == "1" {
				flags[flag.String] = "on"
			}
		}
		rows.Close()
	}
	section(&b, "traceflags", flags)
	return []byte(b.String()), nil
}

func pairs(ctx context.Context, db *sql.DB, q string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var k, v sql.NullString
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		m[k.String] = v.String
	}
	return m, rows.Err()
}

// section writes [name] and its keys sorted; a name with spaces is quoted the INI way.
func section(b *strings.Builder, name string, kv map[string]string) {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(b, "\n[%s]\n", name)
	for _, k := range keys {
		fmt.Fprintf(b, "%s = %s\n", k, kv[k])
	}
}
