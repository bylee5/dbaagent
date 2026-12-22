package diag

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

// TestMySQLCollector runs the collector against a real server, e.g.
// DBA_TEST_MYSQL_DSN='root:testpw@tcp(127.0.0.1:33306)/'.
func TestMySQLCollector(t *testing.T) {
	dsn := os.Getenv("DBA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("DBA_TEST_MYSQL_DSN not set")
	}
	ctx := context.Background()
	conn, err := MySQL{Open: func() (*sql.DB, error) { return sql.Open("mysql", dsn) }}.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	trig := []api.DiagTrigger{{Name: "threads", Source: api.DiagSourceStatus, Var: "threads_running", Op: ">", Value: 1, Cycles: 1},
		{Name: "qps", Source: api.DiagSourceStatus, Var: "Questions", Op: ">", Value: 1, Delta: true, Cycles: 1},
		{Name: "lag", Source: api.DiagSourceReplicaLag, Op: ">", Value: 1, Cycles: 1}}
	vals, err := conn.Values(ctx, trig)
	if err != nil {
		t.Fatal(err)
	}
	if vals["threads"] < 1 || vals["qps"] < 1 {
		t.Fatalf("values %v", vals)
	}
	if _, ok := vals["lag"]; ok {
		t.Fatalf("lag on a server that is no replica: %v", vals)
	}

	dir := t.TempDir()
	const prefix = "2026_12_22_01_02_03"
	w := newWriter(dir, prefix, 50<<20, time.UTC)
	at := time.Now()
	conn.Start(ctx, w, at)
	for i := 0; i < 2; i++ {
		conn.Tick(ctx, w, at.Add(time.Duration(i)*time.Second))
	}
	conn.End(ctx, w, at.Add(2*time.Second))
	if errs := w.Errors(); len(errs) > 0 {
		t.Fatalf("errors: %v", errs)
	}
	read := func(kind string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, prefix+"-"+kind))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	s, err := parse.Mysqladmin(bytes.NewReader(read("mysqladmin")))
	if err != nil || len(s.Times) != 2 || len(s.Get("Questions")) != 2 || s.Get("Uptime")[0] < 1 {
		t.Fatalf("mysqladmin: %v %d", err, len(s.Times))
	}
	pages, err := parse.SplitPages(bytes.NewReader(read("processlist")))
	if err != nil || len(pages) != 2 {
		t.Fatalf("processlist pages %v %d", err, len(pages))
	}
	rows := parse.Vertical(pages[0].Lines)
	found := false
	for _, r := range rows {
		if strings.Contains(r.Get("Info"), "processlist") || r.Get("Command") == "Query" {
			found = true
		}
	}
	if !found {
		t.Fatalf("processlist rows: %+v", rows)
	}
	is := read("innodbstatus1")
	if !strings.Contains(string(is), "BUFFER POOL AND MEMORY") {
		t.Fatalf("innodbstatus1:\n%.500s", is)
	}
	ir := parse.Vertical(strings.Split(string(is), "\n"), parse.ColumnsInnoDBStatus...)
	if len(ir) != 1 || !strings.Contains(ir[0].Get("Status"), "TRANSACTIONS") {
		t.Fatalf("innodbstatus rows %d", len(ir))
	}
	for _, k := range []string{"variables", "innodbstatus2", "mutex-status1", "opentables1", "innodb-trx", "lock-waits"} {
		if _, err := os.Stat(filepath.Join(dir, prefix+"-"+k)); err != nil && k != "innodb-trx" && k != "lock-waits" {
			t.Errorf("%s: %v", k, err)
		}
	}
	if !strings.Contains(string(read("variables")), "innodb_buffer_pool_size") {
		t.Fatal("variables")
	}
}
