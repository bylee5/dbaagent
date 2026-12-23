package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractLogSources(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, err := s.GetLogSource(ctx, "rds-prod"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unset: %v", err)
		}
		start := t0.Add(-time.Hour)
		src := api.LogSource{Name: "rds-prod", Env: api.EnvProd, Kind: api.LogKindRDS,
			Location:    api.LogLocation{Region: "ap-northeast-2", Engines: []string{"mysql"}, MSSQLAuditUser: "audit_ro"},
			SkipManaged: true, CollectorID: "a1", StartAt: &start, Enabled: true, Note: "n", UpdatedBy: "alice", UpdatedAt: t0}
		if err := s.PutLogSource(ctx, src); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetLogSource(ctx, "rds-prod")
		if err != nil || !reflect.DeepEqual(got, src) {
			t.Fatalf("get\n%+v\n%+v %v", got, src, err)
		}
		up := api.LogSource{Name: "up", Env: api.EnvProd, Kind: api.LogKindUpload, UpdatedBy: "bob", UpdatedAt: t0}
		_ = s.PutLogSource(ctx, up)
		src.Enabled, src.CollectorID = false, "a2"
		_ = s.PutLogSource(ctx, src)
		list, err := s.ListLogSources(ctx)
		if err != nil || len(list) != 2 || list[0].Name != "rds-prod" || list[0].CollectorID != "a2" || list[0].Enabled {
			t.Fatalf("list %+v %v", list, err)
		}
		if err := s.DeleteLogSource(ctx, "up"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteLogSource(ctx, "up"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete twice: %v", err)
		}
	})
}

func TestContractLogHostMapCollectorsCursors(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		h := api.LogHostMap{Hostname: "tup1-gamedb-02", Env: api.EnvProd, Engine: "mssql", Encoding: "utf-16le", UpdatedBy: "a", UpdatedAt: t0}
		if err := s.PutLogHostMap(ctx, h); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetLogHostMap(ctx, h.Hostname); err != nil || got != h {
			t.Fatalf("get %+v %v", got, err)
		}
		if l, _ := s.ListLogHostMap(ctx); len(l) != 1 {
			t.Fatalf("list %+v", l)
		}
		if err := s.DeleteLogHostMap(ctx, h.Hostname); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteLogHostMap(ctx, h.Hostname); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}

		c := api.LogCollector{AgentID: "a1", Hostname: "ctl-01", UpdatedBy: "a", UpdatedAt: t0}
		_ = s.PutLogCollector(ctx, c)
		if l, _ := s.ListLogCollectors(ctx); len(l) != 1 || l[0] != c {
			t.Fatalf("collectors %+v", l)
		}
		if err := s.DeleteLogCollector(ctx, "a1"); err != nil {
			t.Fatal(err)
		}

		cs := []api.LogCursor{{Source: "rds:rds-prod/db1/error", AgentID: "a1", Cursor: []byte(`{"ts":1}`), UpdatedAt: t0},
			{Source: "rds:rds-prod/db1/slowquery", AgentID: "a1", Cursor: []byte(`{"ts":2}`), UpdatedAt: t0},
			{Source: "rds:rds-prod_x/db1/error", AgentID: "a1", Cursor: []byte(`{"ts":3}`), UpdatedAt: t0}}
		if err := s.PutLogCursors(ctx, cs); err != nil {
			t.Fatal(err)
		}
		cs[0].Cursor, cs[0].AgentID = []byte(`{"ts":9}`), "a2"
		_ = s.PutLogCursors(ctx, cs[:1])
		got, err := s.ListLogCursors(ctx, "rds:rds-prod/")
		if err != nil || len(got) != 2 || got[0].AgentID != "a2" || string(compactJSON(got[0].Cursor)) != `{"ts":9}` {
			t.Fatalf("cursors %+v %v", got, err)
		}
		_ = s.DeleteLogCursors(ctx, "rds:rds-prod/")
		if got, _ := s.ListLogCursors(ctx, ""); len(got) != 1 || got[0].Source != "rds:rds-prod_x/db1/error" {
			t.Fatalf("after delete %+v", got)
		}
	})
}

func compactJSON(b []byte) []byte {
	var c bytes.Buffer
	_ = json.Compact(&c, b)
	return c.Bytes()
}
