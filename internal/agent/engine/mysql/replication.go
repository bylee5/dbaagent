package mysql

import (
	"context"
	"database/sql"
	"net"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Replication reads the server's replication for the inventory (docs/ha.md 3): SHOW REPLICA
// STATUS (a replica), SHOW REPLICAS (a source) and read_only. Nil when it cannot connect.
func (e *Engine) Replication(ctx context.Context) *api.Replication {
	db, err := e.open()
	if err != nil {
		return nil
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := readReplication(ctx, db)
	if err != nil {
		return nil
	}
	pausedFor(r)
	return r
}

func readReplication(ctx context.Context, db *sql.DB) (*api.Replication, error) {
	r := &api.Replication{Role: api.RoleStandalone, LagSeconds: -1}
	var ro, sro int
	if err := db.QueryRowContext(ctx, "SELECT @@read_only, @@super_read_only").Scan(&ro, &sro); err != nil {
		return nil, err
	}
	r.ReadOnly = ro == 1 || sro == 1
	st, err := queryMaps(ctx, db, "SHOW REPLICA STATUS")
	if err != nil {
		return nil, err
	}
	if len(st) > 0 {
		// one channel is the supported layout; with more, the first is reported
		row := st[0]
		r.Role = api.RoleReplica
		r.Source = net.JoinHostPort(row["Source_Host"], row["Source_Port"])
		r.IO, r.SQL = row["Replica_IO_Running"], row["Replica_SQL_Running"]
		if v, err := strconv.ParseInt(row["Seconds_Behind_Source"], 10, 64); err == nil {
			r.LagSeconds = v
		}
		r.Error = row["Last_SQL_Error"]
		if r.Error == "" {
			r.Error = row["Last_IO_Error"]
		}
		if len(r.Error) > 300 {
			r.Error = r.Error[:300]
		}
	}
	reps, err := queryMaps(ctx, db, "SHOW REPLICAS")
	if err != nil {
		return nil, err
	}
	for _, row := range reps {
		h := row["Host"]
		if h == "" {
			h = row["Server_Id"]
		}
		r.Replicas = append(r.Replicas, net.JoinHostPort(h, row["Port"]))
	}
	if len(r.Replicas) > 0 && r.Role == api.RoleStandalone {
		r.Role = api.RolePrimary
	}
	return r, nil
}

// queryMaps returns each row as column → value (NULL as "").
func queryMaps(ctx context.Context, db *sql.DB, q string) ([]map[string]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]string, len(cols))
		for i, c := range cols {
			m[c] = vals[i].String
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
