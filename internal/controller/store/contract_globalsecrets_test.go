package store

import (
	"errors"
	"strconv"
	"testing"
)

func TestContractGlobalSecrets(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db-a")
		put := func(val string) int {
			t.Helper()
			v, err := s.PutGlobalSecret(ctx, "datadog.api_key", "alice", t0, func(v int) (string, []byte, []byte, error) {
				return "k1", []byte("w" + strconv.Itoa(v)), []byte(val), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		if _, err := s.GetGlobalSecret(ctx, "datadog.api_key", 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("none yet: %v", err)
		}
		if v := put("one"); v != 1 {
			t.Fatalf("first %d", v)
		}
		if v := put("two"); v != 2 {
			t.Fatalf("second %d", v)
		}
		r, err := s.GetGlobalSecret(ctx, "datadog.api_key", 0)
		if err != nil || r.Version != 2 || string(r.Ciphertext) != "two" || r.AgentID != "" || r.CreatedBy != "alice" {
			t.Fatalf("latest: %+v %v", r, err)
		}
		if r, _ := s.GetGlobalSecret(ctx, "datadog.api_key", 1); string(r.Ciphertext) != "one" {
			t.Fatalf("version 1: %+v", r)
		}
		// not an agent's secret
		if l, _ := s.ListSecrets(ctx, ""); len(l) != 0 {
			t.Fatalf("listed with the agents' secrets: %+v", l)
		}
		if _, err := s.PutSecret(ctx, "a1", "mysql.x", "agent", t0, func(int) (string, []byte, []byte, error) {
			return "k0", []byte("w"), []byte("c"), nil
		}); err != nil {
			t.Fatal(err)
		}
		ids, err := s.SecretKeyIDs(ctx)
		if err != nil || len(ids) != 2 || ids[0] != "k0" || ids[1] != "k1" {
			t.Fatalf("key ids: %v %v", ids, err)
		}
		n, err := s.RewrapSecrets(ctx, func(rec SecretRecord) (string, []byte, error) {
			return "k2", append([]byte("re-"), rec.WrappedDEK...), nil
		})
		if err != nil || n != 3 {
			t.Fatalf("rewrap: %d %v", n, err)
		}
		r, _ = s.GetGlobalSecret(ctx, "datadog.api_key", 2)
		if r.KeyID != "k2" || string(r.WrappedDEK) != "re-w2" || string(r.Ciphertext) != "two" {
			t.Fatalf("rewrapped: %+v", r)
		}
	})
}
