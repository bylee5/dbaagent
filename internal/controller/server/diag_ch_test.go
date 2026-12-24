package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/diag/parse"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// TestDiagClickHouse stores captures in the ClickHouse of DBA_TEST_CLICKHOUSE_URL (0003 applied)
// through the relay account, reads them back as the reader and deletes them (docs/diag.md 6, D6).
func TestDiagClickHouse(t *testing.T) {
	e := newCHEnv(t)
	ctx := context.Background()
	if b, err := e.admin.Query(ctx, "EXISTS TABLE dba_logs_prod.diag_captures", nil); err != nil || strings.TrimSpace(string(b)) != "1" {
		t.Skipf("0003_diag.sql not applied: %s %v", b, err)
	}
	relay := "t_relay_" + strings.TrimPrefix(e.host, "l4t-")
	exec := func(sql string) {
		t.Helper()
		if _, err := e.admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE USER " + relay + " IDENTIFIED WITH sha256_password BY 'relay-pw-1'")
	t.Cleanup(func() { _, _ = e.admin.Exec(context.Background(), "DROP USER IF EXISTS "+relay) })
	for _, db := range []string{"dba_logs_prod", "dba_logs_dev"} {
		for _, tb := range diagTables { // as deploy/clickhouse/accounts.sql
			exec("GRANT INSERT, ALTER DELETE ON " + db + "." + tb + " TO " + relay)
		}
	}
	old := chUserRelay
	chUserRelay = relay
	t.Cleanup(func() { chUserRelay = old })
	if w := e.as("root", "PUT", "/v1/log/secrets/"+logSecretRelay, api.PutSecretRequest{Value: "relay-pw-1"}); w.Code != http.StatusOK {
		t.Fatalf("relay secret: %d %s", w.Code, w.Body)
	}
	t.Cleanup(func() {
		for _, db := range []string{"dba_logs_prod", "dba_logs_dev"} {
			for _, tb := range diagTables {
				_, _ = e.admin.Exec(context.Background(), "ALTER TABLE "+db+"."+tb+" DELETE WHERE host = '"+e.host+"' SETTINGS mutations_sync = 1")
			}
		}
	})

	e.s.diag.rec = nil
	rec, err := e.s.diagStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.(*chDiag); !ok {
		t.Fatalf("store %T", rec)
	}
	before, err := rec.total(ctx)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strings.TrimPrefix(e.host, "l4t-")
	at := e.clock.Add(-time.Hour)
	id := func(n int) string {
		return at.Format("20060102T150405Z") + "-" + (suffix + "000000")[:5] + string(rune('a'+n))
	}
	stamp := func(d api.DiagCapture, env api.Env) api.DiagCapture {
		d.Env, d.Hostname, d.AgentID, d.RecordedAt = env, e.host, "a-"+suffix, d.FinishedAt.Add(5*time.Second)
		return d
	}
	my := stamp(sample(t, "mysql-9.7.4-ptstalk.tar.gz", id(0), api.EngineMySQL, "threads_running", at), api.EnvProd)
	mg := stamp(sample(t, "mongodb-9.0.8.tar.gz", id(1), api.EngineMongoDB, "connections", at.Add(time.Minute)), api.EnvDev)
	failed := stamp(api.DiagCapture{ID: id(2), Engine: api.EngineMySQL, Trigger: "cpu", Status: api.DiagFailed, Message: "묶음 확인 실패",
		StartedAt: at.Add(2 * time.Minute), FinishedAt: at.Add(2*time.Minute + 30*time.Second)}, api.EnvProd)
	var myRows parse.BundleRows
	for _, d := range []api.DiagCapture{my, mg, failed} {
		var rows parse.BundleRows
		data := d.Data
		if data != nil {
			if rows, err = parse.ReadRows(data, parse.DefaultLimits, d.StartedAt); err != nil {
				t.Fatal(err)
			}
		}
		if d.ID == my.ID {
			myRows = rows
		}
		d.Data = nil
		if err := rec.create(ctx, d, data, rows, e.s.diagExpire(ctx, d)); err != nil {
			t.Fatalf("create %s: %v", d.ID, err)
		}
	}

	got, err := rec.get(ctx, my.ID)
	if err != nil || got.Status != api.DiagOK || got.Hostname != e.host || got.Env != api.EnvProd || got.Size != my.Size ||
		got.SHA256 != my.SHA256 || len(got.Files) != len(my.Files) || got.Files[3] != my.Files[3] || got.Values["threads_running"] != 182 ||
		!got.StartedAt.Equal(my.StartedAt) || !got.RecordedAt.Equal(my.RecordedAt) {
		t.Fatalf("get %+v %v", got, err)
	}
	if _, err := rec.get(ctx, "20990101T000000Z-zzzzzz"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	l, err := rec.list(ctx, store.DiagFilter{Hostname: e.host})
	if err != nil || len(l) != 3 || l[0].ID != failed.ID || l[2].ID != my.ID {
		t.Fatalf("list %d %v", len(l), err)
	}
	if l, _ := rec.list(ctx, store.DiagFilter{Hostname: e.host, Env: api.EnvDev}); len(l) != 1 || l[0].ID != mg.ID {
		t.Fatalf("dev %+v", l)
	}
	if l, _ := rec.list(ctx, store.DiagFilter{Hostname: e.host, Status: api.DiagOK, Oldest: true, Limit: 1}); len(l) != 1 || l[0].ID != my.ID {
		t.Fatalf("oldest ok %+v", l)
	}
	for _, d := range []api.DiagCapture{my, mg} {
		b, err := rec.blob(ctx, d)
		if err != nil || !bytes.Equal(b, d.Data) {
			t.Fatalf("blob %s: %d bytes %v", d.ID, len(b), err)
		}
	}
	if n, _ := rec.total(ctx); n-before != my.Size+mg.Size {
		t.Fatalf("total %d (before %d)", n, before)
	}

	// the rows: as many as parsed, and the session digests are the slow log's (logparse)
	count := func(db, table, id string) string {
		t.Helper()
		b, err := e.admin.Query(ctx, "SELECT count() FROM "+db+"."+table+" WHERE capture_id = {id:String}", map[string]string{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	for table, want := range map[string]int{"diag_sessions": len(myRows.Sessions), "diag_status": len(myRows.Status), "diag_os": len(myRows.OS)} {
		if n := count("dba_logs_prod", table, my.ID); n != strconv.Itoa(want) || want == 0 {
			t.Errorf("%s: %s rows, parsed %d", table, n, want)
		}
	}
	var q string
	for _, s := range myRows.Sessions {
		if s.Query != "" {
			q = s.Query
			break
		}
	}
	b, err := e.admin.Query(ctx, "SELECT fingerprint, digest FROM dba_logs_prod.diag_sessions WHERE capture_id = {id:String} AND query = {q:String} LIMIT 1 FORMAT TabSeparated",
		map[string]string{"id": my.ID, "q": q})
	fp := logparse.Fingerprint(q)
	if err != nil || q == "" || string(b) != fp+"\t"+logparse.Digest(fp)+"\n" {
		t.Fatalf("session digest %q for %q: %v", b, q, err)
	}
	if n := count("dba_logs_dev", "diag_sessions", mg.ID); n == "0" {
		t.Error("no mongodb sessions")
	}
	b, _ = e.admin.Query(ctx, "SELECT toString(any(expire_at)) FROM dba_logs_prod.diag_captures WHERE capture_id = {id:String}", map[string]string{"id": failed.ID})
	if want := failed.RecordedAt.Add(diagFailedKeep).UTC().Format("2006-01-02 15:04:05"); strings.TrimSpace(string(b)) != want {
		t.Errorf("failed expire_at %s, want %s", b, want)
	}

	// remove: every table, then the capture is gone
	if err := rec.remove(ctx, my); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.get(ctx, my.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after remove: %v", err)
	}
	for _, table := range diagTables {
		if n := count("dba_logs_prod", table, my.ID); n != "0" {
			t.Errorf("%s: %s rows left", table, n)
		}
	}
	if _, err := rec.blob(ctx, my); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("blob after remove: %v", err)
	}
}
