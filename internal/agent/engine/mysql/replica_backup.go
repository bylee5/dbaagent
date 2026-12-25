package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// A logical DB backup on a running replica (docs/ha.md 7.4, DESIGN 7.4 step 4) stops the SQL
// thread, dumps without a lock or a long transaction (the data does not change meanwhile) and
// starts it again. The inventory reports the pause so that the controller does not alert on
// the stopped thread, nor on the lag until the replica catches up.

// replPause is the pause the inventory reports; one MySQL server per host.
type replPause struct {
	reason  string
	resumed bool // the SQL thread runs again: cleared once the lag is under ReplLagWarn
}

var paused atomic.Pointer[replPause]

// pausedFor fills r.Paused and ends a pause once the replica has caught up.
func pausedFor(r *api.Replication) {
	p := paused.Load()
	if p == nil || r == nil {
		return
	}
	if p.resumed && (r.SQL != "Yes" || (r.LagSeconds >= 0 && r.LagSeconds < api.ReplLagWarn)) {
		// caught up, or stopped again by something else: alerts as usual
		paused.CompareAndSwap(p, nil)
		return
	}
	r.Paused = p.reason
}

// replicaDump is a paused replica: the position the dump stands for.
type replicaDump struct {
	Source string
	GTID   string
	File   string
	Pos    int64
	resume func(ctx context.Context) error
}

// pauseReplica stops the SQL thread of a replica whose replication runs and returns the
// position; nil (and no error) when the server is not such a replica.
func pauseReplica(ctx context.Context, db *sql.DB, backupID string) (*replicaDump, error) {
	r, err := readReplication(ctx, db)
	if err != nil || r.Role != api.RoleReplica || r.IO != "Yes" || r.SQL != "Yes" {
		return nil, nil
	}
	p := &replPause{reason: "backup " + backupID}
	paused.Store(p)
	if _, err := db.ExecContext(ctx, "STOP REPLICA SQL_THREAD"); err != nil {
		paused.CompareAndSwap(p, nil)
		return nil, fmt.Errorf("STOP REPLICA SQL_THREAD: %w", err)
	}
	d := &replicaDump{Source: r.Source}
	d.resume = func(ctx context.Context) error {
		_, err := db.ExecContext(ctx, "START REPLICA SQL_THREAD")
		if err != nil {
			paused.CompareAndSwap(p, nil) // stopped for real now: let it alert
			return fmt.Errorf("START REPLICA SQL_THREAD: %w", err)
		}
		paused.CompareAndSwap(p, &replPause{reason: p.reason, resumed: true})
		return nil
	}
	if d.GTID, d.File, d.Pos, err = position(ctx, db); err != nil {
		_ = d.resume(context.WithoutCancel(ctx))
		return nil, err
	}
	return d, nil
}

// position is the server's gtid_executed and binlog file and position.
func position(ctx context.Context, db *sql.DB) (gtid, file string, pos int64, err error) {
	if err = db.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&gtid); err != nil {
		return
	}
	rows, err := queryMaps(ctx, db, "SHOW BINARY LOG STATUS")
	if err != nil {
		if rows, err = queryMaps(ctx, db, "SHOW MASTER STATUS"); err != nil { // before 8.2
			return
		}
	}
	if len(rows) > 0 {
		file = rows[0]["File"]
		pos, _ = strconv.ParseInt(rows[0]["Position"], 10, 64)
	}
	return
}

// finish starts the SQL thread again and reports whether the data stayed still during the
// dump (gtid_executed unchanged).
func (d *replicaDump) finish(ctx context.Context, db *sql.DB) (still bool, err error) {
	ctx = context.WithoutCancel(ctx)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var gtid string
	gerr := db.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&gtid)
	if err := d.resume(ctx); err != nil {
		return false, err
	}
	return gerr == nil && gtid == d.GTID, gerr
}
