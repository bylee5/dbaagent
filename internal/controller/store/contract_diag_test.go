package store

import (
	"bytes"
	"errors"
	"reflect"
	"testing"
	"time"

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

func TestContractDiagCaptures(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mk := func(id, host string, at time.Time, status string) api.DiagCapture {
			return api.DiagCapture{ID: id, AgentID: "a-" + host, Hostname: host, Env: api.EnvProd, Engine: api.EngineMySQL, Trigger: "threads",
				Values: map[string]float64{"threads": 150}, Status: status, StartedAt: at, FinishedAt: at.Add(30 * time.Second), RecordedAt: at.Add(time.Minute),
				Size: 100, SHA256: "ab", Files: []api.DiagFile{{Name: "2026_12_22_01_02_03-ps", Size: 10}}, Errors: []string{"top: none"}}
		}
		data := []byte("bundle")
		a := mk("20261222T010203Z-aaaaaa", "db1", t0, api.DiagOK)
		a.Data = data // never stored in the record
		if err := s.CreateDiagCapture(ctx, a, data); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateDiagCapture(ctx, a, data); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate: %v", err)
		}
		b := mk("20261222T020203Z-bbbbbb", "db2", t0.Add(time.Hour), api.DiagFailed)
		b.Message, b.Values, b.Files, b.Errors, b.Size = "broken", nil, nil, nil, 0
		if err := s.CreateDiagCapture(ctx, b, nil); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetDiagCapture(ctx, a.ID)
		a.Data = nil
		if err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("get\n%+v\n%+v %v", got, a, err)
		}
		if blob, err := s.GetDiagBlob(ctx, a.ID); err != nil || !bytes.Equal(blob, data) {
			t.Fatalf("blob %q %v", blob, err)
		}
		if _, err := s.GetDiagBlob(ctx, b.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("no blob: %v", err)
		}
		if n, err := s.DiagBlobBytes(ctx); err != nil || n != 100 {
			t.Fatalf("bytes %d %v", n, err)
		}
		list, _ := s.ListDiagCaptures(ctx, DiagFilter{})
		if len(list) != 2 || list[0].ID != b.ID {
			t.Fatalf("newest first %+v", list)
		}
		list, _ = s.ListDiagCaptures(ctx, DiagFilter{Oldest: true, Limit: 1})
		if len(list) != 1 || list[0].ID != a.ID {
			t.Fatalf("oldest %+v", list)
		}
		for _, f := range []DiagFilter{{Hostname: "db2"}, {Status: api.DiagFailed}, {Since: t0.Add(time.Minute)}, {Env: api.EnvProd, Engine: api.EngineMySQL, Until: t0.Add(2 * time.Hour), Since: t0.Add(time.Second)}} {
			if l, _ := s.ListDiagCaptures(ctx, f); len(l) != 1 || l[0].ID != b.ID {
				t.Fatalf("filter %+v: %+v", f, l)
			}
		}
		if l, _ := s.ListDiagCaptures(ctx, DiagFilter{Trigger: "nope"}); len(l) != 0 {
			t.Fatal("trigger filter")
		}
		if err := s.DeleteDiagBlob(ctx, b.ID, "x", t0); !errors.Is(err, ErrConflict) {
			t.Fatalf("failed has no blob: %v", err)
		}
		if err := s.DeleteDiagBlob(ctx, "20261222T000000Z-000000", "x", t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown: %v", err)
		}
		at := t0.Add(48 * time.Hour)
		if err := s.DeleteDiagBlob(ctx, a.ID, "보존", at); err != nil {
			t.Fatal(err)
		}
		got, _ = s.GetDiagCapture(ctx, a.ID)
		if got.Status != api.DiagDeleted || got.Message != "보존" || got.DeletedAt == nil || !got.DeletedAt.Equal(at) {
			t.Fatalf("deleted %+v", got)
		}
		if _, err := s.GetDiagBlob(ctx, a.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("blob left: %v", err)
		}
		if n, _ := s.DiagBlobBytes(ctx); n != 0 {
			t.Fatalf("bytes %d", n)
		}
		if err := s.DeleteDiagCapture(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetDiagCapture(ctx, a.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("record left: %v", err)
		}
		_ = s.DeleteDiagCapture(ctx, "unknown")
	})
}

// TestContractDiagLargeBlob stores a bundle at the size limit: the metadata database's
// max_allowed_packet must take it (docs/diag.md 6.1).
func TestContractDiagLargeBlob(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		data := bytes.Repeat([]byte{0x5a}, api.DiagMaxBundle)
		d := api.DiagCapture{ID: "20261222T010203Z-ffffff", AgentID: "a", Hostname: "db1", Env: api.EnvDev, Engine: api.EngineMySQL,
			Trigger: "manual", Status: api.DiagOK, Size: int64(len(data)), StartedAt: t0, FinishedAt: t0, RecordedAt: t0}
		if err := s.CreateDiagCapture(ctx, d, data); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetDiagBlob(ctx, d.ID)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%d bytes back, %v", len(got), err)
		}
	})
}
