package postgresql

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// replicationSQL reads the streaming replication in one row (docs/ha.md 3): in recovery, the
// WAL receiver (status;host;port), replay paused, the replay lag (0 when everything received
// is replayed: an idle primary sends nothing), and the standbys of a primary.
const replicationSQL = `SELECT pg_is_in_recovery(),
  coalesce((SELECT status || ';' || coalesce(sender_host, '') || ';' || coalesce(sender_port::text, '') FROM pg_stat_wal_receiver LIMIT 1), ''),
  CASE WHEN pg_is_in_recovery() THEN pg_is_wal_replay_paused() ELSE false END,
  CASE WHEN NOT pg_is_in_recovery() THEN -1
       WHEN pg_last_wal_receive_lsn() = pg_last_wal_replay_lsn() THEN 0
       ELSE coalesce(extract(epoch FROM now() - pg_last_xact_replay_timestamp())::bigint, -1) END,
  coalesce((SELECT string_agg(coalesce(host(client_addr), 'local') || ';' || application_name || ';' || state, ',') FROM pg_stat_replication), '')`

// Replication reads the server's streaming replication for the inventory. Nil when psql
// cannot run.
func (e *Engine) Replication(ctx context.Context) *api.Replication {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := e.Query(ctx, replicationSQL)
	if err != nil {
		return nil
	}
	return parseReplication(out)
}

func parseReplication(out string) *api.Replication {
	f := strings.Split(out, "|")
	if len(f) != 5 {
		return nil
	}
	r := &api.Replication{Role: api.RoleStandalone, LagSeconds: -1}
	if f[0] == "t" {
		r.Role, r.ReadOnly, r.SQL = api.RoleReplica, true, "Yes"
		r.IO = "No"
		if w := strings.Split(f[1], ";"); len(w) == 3 {
			if w[0] == "streaming" {
				r.IO = "Yes"
			} else {
				r.IO = w[0]
			}
			r.Source = net.JoinHostPort(w[1], w[2])
		}
		if r.Source == "" {
			r.Source = "(no WAL receiver)" // restoring from the archive only
		}
		if f[2] == "t" {
			r.SQL = "No (replay paused)"
		}
		r.LagSeconds, _ = strconv.ParseInt(f[3], 10, 64)
	}
	for _, s := range strings.Split(f[4], ",") {
		if p := strings.Split(s, ";"); len(p) == 3 {
			r.Replicas = append(r.Replicas, p[0]+" "+p[1]+" "+p[2])
		}
	}
	if len(r.Replicas) > 0 && r.Role == api.RoleStandalone {
		r.Role = api.RolePrimary
	}
	return r
}
