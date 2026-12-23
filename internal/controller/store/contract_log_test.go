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

func TestContractLogPolicies(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, err := s.GetLogPolicy(ctx, api.EnvProd, "db1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unset: %v", err)
		}
		p := api.DefaultLogPolicy(api.EnvProd, "db1")
		p.Enabled, p.Builtin, p.BackfillHours, p.MaxLinesPerSec, p.UpdatedBy, p.UpdatedAt = true, false, 2, 1000, "alice", t0
		if err := s.PutLogPolicy(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetLogPolicy(ctx, api.EnvProd, "db1")
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("get\n%+v\n%+v %v", got, p, err)
		}
		p.Sources, p.Enabled = nil, false
		_ = s.PutLogPolicy(ctx, p)
		if got, _ := s.GetLogPolicy(ctx, api.EnvProd, "db1"); got.Sources != nil || got.Enabled {
			t.Fatalf("cleared %+v", got)
		}
		q := api.DefaultLogPolicy(api.EnvDev, "db0")
		q.Builtin, q.UpdatedBy, q.UpdatedAt = false, "bob", t0
		_ = s.PutLogPolicy(ctx, q)
		list, err := s.ListLogPolicies(ctx)
		if err != nil || len(list) != 2 || list[0].Env != api.EnvDev || list[1].Hostname != "db1" {
			t.Fatalf("list %+v %v", list, err)
		}
	})
}

func TestContractLogStatus(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		last := t0.Add(-time.Minute)
		mk := func(agent, host, src, state string) api.LogStatus {
			return api.LogStatus{AgentID: agent, Env: api.EnvProd, Hostname: host, UpdatedAt: t0,
				LogSourceStatus: api.LogSourceStatus{Source: src, State: state, File: "/data/mysql/logs/error.log", LagSec: 1.5,
					LastSentAt: &last, Lines: 10, Gaps: 1, Error: ""}}
		}
		a := []api.LogStatus{mk("a1", "db1", "mysql_error", api.LogStateOK), mk("a1", "db1", "mysql_slow", api.LogStateWaiting)}
		a[1].Cursor = json.RawMessage(`{"token":"x"}`)
		a[1].LastSentAt = nil
		if err := s.PutLogStatus(ctx, a, "a1"); err != nil {
			t.Fatal(err)
		}
		_ = s.PutLogStatus(ctx, []api.LogStatus{mk("a2", "db2", "mongod", api.LogStateFailing)}, "a2")
		all, err := s.ListLogStatus(ctx, "")
		if err != nil || len(all) != 3 {
			t.Fatalf("all %+v %v", all, err)
		}
		got, _ := s.ListLogStatus(ctx, "db1")
		for i := range got { // MySQL rewrites JSON spacing
			if got[i].Cursor != nil {
				var c bytes.Buffer
				_ = json.Compact(&c, got[i].Cursor)
				got[i].Cursor = c.Bytes()
			}
		}
		if len(got) != 2 || !reflect.DeepEqual(got, a) {
			t.Fatalf("db1\n%+v\n%+v", got, a)
		}
		// a report replaces the agent's earlier one
		_ = s.PutLogStatus(ctx, a[:1], "a1")
		if got, _ := s.ListLogStatus(ctx, "db1"); len(got) != 1 {
			t.Fatalf("replace %+v", got)
		}
	})
}
