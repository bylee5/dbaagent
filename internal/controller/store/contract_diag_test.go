package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractDiagPolicies(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, err := s.GetDiagPolicy(ctx, api.EnvProd, "db1", api.EngineMySQL); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unset: %v", err)
		}
		p := api.DefaultDiagPolicy(api.EnvProd, "db1", api.EngineMySQL)
		p.Enabled, p.Builtin, p.Options.Lsof, p.UpdatedBy, p.UpdatedAt = true, false, true, "alice", t0
		if err := s.PutDiagPolicy(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetDiagPolicy(ctx, api.EnvProd, "db1", api.EngineMySQL)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("get\n%+v\n%+v %v", got, p, err)
		}
		p.Triggers, p.Enabled = nil, false
		_ = s.PutDiagPolicy(ctx, p)
		if got, _ := s.GetDiagPolicy(ctx, api.EnvProd, "db1", api.EngineMySQL); got.Triggers != nil || got.Enabled {
			t.Fatalf("cleared %+v", got)
		}
		m := api.DefaultDiagPolicy(api.EnvProd, "db1", api.EngineMongoDB)
		m.Builtin, m.UpdatedBy, m.UpdatedAt = false, "bob", t0
		_ = s.PutDiagPolicy(ctx, m)
		list, err := s.ListDiagPolicies(ctx)
		if err != nil || len(list) != 2 || list[0].Engine != api.EngineMongoDB || list[1].Engine != api.EngineMySQL {
			t.Fatalf("list %+v %v", list, err)
		}
	})
}
