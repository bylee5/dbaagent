package clickhouse

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/logparse"
)

func TestNewURL(t *testing.T) {
	for u, ok := range map[string]bool{"https://ch:8443": true, "http://127.0.0.1:8123": true, "http://localhost:8123": true,
		"http://ch.internal:8123": false, "ftp://x": false, "nope": false} {
		if _, err := New(u, "u", "p", ""); (err == nil) != ok {
			t.Errorf("New(%q) err=%v", u, err)
		}
	}
	if _, err := New("https://ch:8443", "u", "p", "not pem"); err == nil {
		t.Error("bad CA accepted")
	}
}

func TestPermanent(t *testing.T) {
	for _, c := range []struct {
		e    Error
		perm bool
	}{{Error{Status: 404, Code: 60}, true}, {Error{Status: 500, Code: 16}, true}, {Error{Status: 503}, false},
		{Error{Status: 500, Code: 241}, false}, {Error{Status: 429}, false}, {Error{Status: 403, Code: 497}, true}} {
		if c.e.Permanent() != c.perm {
			t.Errorf("%+v Permanent = %v", c.e, !c.perm)
		}
	}
}

// testClient is the ClickHouse of DBA_TEST_CLICKHOUSE_URL (http://user:pw@127.0.0.1:38123) with
// deploy/clickhouse/apply.sh schema applied.
func testClient(t *testing.T) *Client {
	raw := os.Getenv("DBA_TEST_CLICKHOUSE_URL")
	if raw == "" {
		t.Skip("DBA_TEST_CLICKHOUSE_URL not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	user := u.User.Username()
	u.User = nil
	c, err := New(u.String(), user, pw, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Query(context.Background(), "EXISTS TABLE dba_logs_dev.logs", nil)
	if err != nil || strings.TrimSpace(string(b)) != "1" {
		t.Skipf("schema not applied (apply.sh schema): %s %v", b, err)
	}
	return c
}

func TestInsertAndQuery(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	host := "chtest-" + time.Now().Format("150405.000000")
	r := &logparse.LogRow{Meta: logparse.Meta{TS: logparse.Time{Time: time.Now()}, Env: "dev", Host: host, Engine: "mysql",
		Source: "mysql_error", RowID: logparse.RowID(host, "1")}, Level: "error", Message: "test 'quoted' 한글",
		Attrs: map[string]string{"thread": "1"}}
	for i := 0; i < 2; i++ { // the same row twice folds to one (6.3)
		b := logparse.NewBatch(logparse.TableLogs)
		if err := b.Add(r); err != nil {
			t.Fatal(err)
		}
		if err := c.Insert(ctx, "dba_logs_dev", "logs", b.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	out, err := c.Query(ctx, "SELECT count(), any(message) FROM dba_logs_dev.logs WHERE host = {h:String} SETTINGS final = 1 FORMAT TSVRaw",
		map[string]string{"h": host})
	if err != nil || string(out) != "1\ttest 'quoted' 한글\n" {
		t.Fatalf("query %q %v", out, err)
	}

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write([]byte(`{"ts":"2026-12-23 00:00:00.000000","no_such_column":1}` + "\n"))
	_ = w.Close()
	err = c.Insert(ctx, "dba_logs_dev", "logs", gz.Bytes())
	var ce *Error
	if !errors.As(err, &ce) || !ce.Permanent() {
		t.Fatalf("unknown column: %v", err)
	}
	if err := c.Insert(ctx, "dba_logs_dev", "no_table", gz.Bytes()); !errors.As(err, &ce) || !ce.Permanent() {
		t.Fatalf("unknown table: %v", err)
	}
	if err := c.Insert(ctx, "dba_logs_dev; DROP", "logs", nil); err == nil {
		t.Fatal("bad name accepted")
	}
}
