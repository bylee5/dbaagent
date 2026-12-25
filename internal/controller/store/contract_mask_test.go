package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractMaskSets(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, err := s.GetMaskSet(ctx, "users"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unset: %v", err)
		}
		m := api.MaskSet{Name: "users", Engine: api.EngineMySQL, Note: "개인정보", UpdatedBy: "alice", UpdatedAt: t0,
			Rules: []api.MaskRule{{DB: "app", Table: "users", Column: "email", Method: api.MaskEmail},
				{DB: "app", Table: "users", Column: "name", Method: api.MaskFixed, Value: "홍길동"}}}
		if err := s.PutMaskSet(ctx, m); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetMaskSet(ctx, "users")
		if err != nil || !reflect.DeepEqual(got, m) {
			t.Fatalf("get\n%+v\n%+v %v", got, m, err)
		}
		m.Rules = m.Rules[:1]
		_ = s.PutMaskSet(ctx, m)
		_ = s.PutMaskSet(ctx, api.MaskSet{Name: "a-orders", Engine: api.EngineMongoDB, UpdatedBy: "bob", UpdatedAt: t0,
			Rules: []api.MaskRule{{DB: "shop", Table: "orders", Column: "buyer.phone", Method: api.MaskKeepLast}}})
		list, err := s.ListMaskSets(ctx)
		if err != nil || len(list) != 2 || list[0].Name != "a-orders" || len(list[1].Rules) != 1 {
			t.Fatalf("list %+v %v", list, err)
		}
		if err := s.DeleteMaskSet(ctx, "users"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteMaskSet(ctx, "users"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete twice: %v", err)
		}
	})
}
