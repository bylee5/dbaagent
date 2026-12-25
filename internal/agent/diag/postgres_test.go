package diag

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

// fakePG answers the collector's queries by what they read.
func fakePG(ctx context.Context, q string) ([]string, [][]*string, error) {
	switch {
	case strings.HasPrefix(q, "SELECT 1"):
		return []string{"?column?"}, [][]*string{{strp("1")}}, nil
	case strings.Contains(q, "AS replica_lag"):
		return []string{"connections", "active", "lock_waits", "xact_commit", "replica_lag"},
			[][]*string{{strp("12"), strp("7"), strp("2"), strp("1000"), nil}}, nil
	case strings.Contains(q, "pg_blocking_pids"):
		return []string{"waiting_pid", "waiting_db", "wait_sec", "wait_event_type", "wait_event", "waiting_query", "blocking_pid"},
			[][]*string{{strp("201"), strp("app"), strp("9"), strp("Lock"), strp("transactionid"), strp("update t set a = 1 where id = 5"), strp("200")}}, nil
	case strings.Contains(q, "FROM pg_stat_activity WHERE pid"):
		return []string{"pid", "usename", "datname", "backend_type", "state", "wait_event_type", "query_sec", "query"},
			[][]*string{{strp("200"), strp("app"), strp("app"), strp("client backend"), strp("idle in transaction"), nil, strp("30"), strp("select 1")},
				{strp("201"), strp("app"), strp("app"), strp("client backend"), strp("active"), strp("Lock"), strp("9"), strp("update t set a = 1 where id = 5")}}, nil
	default:
		return []string{"name", "setting"}, [][]*string{{strp("max_connections"), strp("100")}}, nil
	}
}

func TestPostgresCollector(t *testing.T) {
	ctx := context.Background()
	conn, err := Postgres{Rows: fakePG}.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	v, err := conn.Values(ctx, []api.DiagTrigger{{Name: "act", Source: api.DiagSourcePGStat, Var: "active"},
		{Name: "lag", Source: api.DiagSourceReplicaLag}, {Name: "cpu", Source: api.DiagSourceCPU}})
	if err != nil || v["act"] != 7 || len(v) != 1 {
		t.Fatalf("values %v %v (a primary has no lag value)", v, err)
	}
	dir := t.TempDir()
	w := newWriter(dir, "p", 1<<20, time.UTC)
	at := time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC)
	conn.Start(ctx, w, at)
	conn.Tick(ctx, w, at)
	conn.Tick(ctx, w, at.Add(time.Second))
	conn.End(ctx, w, at.Add(2*time.Second))
	if len(w.Errors()) > 0 {
		t.Fatal(w.Errors())
	}
	read := func(kind string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, "p-"+kind))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, k := range []string{"pg-settings", "pg-stat-database1", "pg-stat-database2", "pg-replication1", "pg-replication2"} {
		read(k)
	}
	st, err := parse.StatusPoints("pgstat", bytes.NewReader(read("pgstat")), at)
	if err != nil || len(st) != 8 { // 4 numbers a tick, the NULL lag left out
		t.Fatalf("pgstat %v %+v", err, st)
	}
	ss, err := parse.Sessions("pg-activity", bytes.NewReader(read("pg-activity")), at)
	if err != nil || len(ss) != 4 || ss[1].SID != "201" || !ss[1].Waiting || ss[0].State != "idle in transaction" || ss[0].TimeSec != 30 {
		t.Fatalf("activity %v %+v", err, ss)
	}
	lw, err := parse.Sessions("pg-lock-waits", bytes.NewReader(read("pg-lock-waits")), at)
	if err != nil || len(lw) != 2 || lw[0].BlockingSID != "200" || lw[0].State != "Lock transactionid" || lw[0].DB != "app" {
		t.Fatalf("lock waits %v %+v", err, lw)
	}
}
