package store

import (
	"errors"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractMaintenance(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "h1")
		if err := s.SetMaintWindow(ctx, "a1", "mon,thu 02:00-04:00"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetAutoUpgrade(ctx, "a1", api.AutoUpgradeOn); err != nil {
			t.Fatal(err)
		}
		mustAgent(t, s, "a1", "h1") // a re-enrollment upsert keeps both
		if a, _ := s.GetAgent(ctx, "a1"); a.AutoUpgrade != api.AutoUpgradeOn || a.MaintWindow != "mon,thu 02:00-04:00" {
			t.Fatalf("agent %q %q", a.AutoUpgrade, a.MaintWindow)
		}
		if err := s.SetAutoUpgrade(ctx, "ghost", "off"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ghost: %v", err)
		}

		if es, err := s.ListEnvAutoUpgrade(ctx); err != nil || len(es) != 0 {
			t.Fatalf("envs %v %v", es, err)
		}
		for _, on := range []bool{true, false} {
			if err := s.SetEnvAutoUpgrade(ctx, api.EnvAutoUpgrade{Env: api.EnvDev, Enabled: on, UpdatedBy: "alice", UpdatedAt: t0}); err != nil {
				t.Fatal(err)
			}
		}
		if es, _ := s.ListEnvAutoUpgrade(ctx); len(es) != 1 || es[0].Enabled || es[0].UpdatedBy != "alice" || !es[0].UpdatedAt.Equal(t0.Truncate(time.Microsecond)) {
			t.Fatalf("envs %+v", es)
		}

		put := func(prog, repo, ver string) {
			t.Helper()
			if err := s.PutRecommendation(ctx, api.Recommendation{Program: prog, Repo: repo, Version: ver, SetBy: "alice", SetAt: t0}); err != nil {
				t.Fatal(err)
			}
		}
		put("node_exporter", "node-exporter1", "2:1.9.0-1.DBA")
		put("mysql", "mysql84", "2:8.4.12-1.DBA")
		put("node_exporter", "node-exporter1", "2:1.9.1-1.DBA")
		rs, err := s.ListRecommendations(ctx)
		if err != nil || len(rs) != 2 || rs[0].Program != "mysql" || rs[1].Version != "2:1.9.1-1.DBA" || rs[1].HaltedAt != nil {
			t.Fatalf("recs %+v %v", rs, err)
		}
		if ok, _ := s.HaltRecommendation(ctx, "node_exporter", "node-exporter1", "2:1.9.0-1.DBA", "old", t0); ok {
			t.Fatal("halted a version no longer recommended")
		}
		if ok, err := s.HaltRecommendation(ctx, "node_exporter", "node-exporter1", "2:1.9.1-1.DBA", "change c-1 failed", t0); !ok || err != nil {
			t.Fatalf("halt %v %v", ok, err)
		}
		if ok, _ := s.HaltRecommendation(ctx, "node_exporter", "node-exporter1", "2:1.9.1-1.DBA", "again", t0); ok {
			t.Fatal("halted twice")
		}
		rs, _ = s.ListRecommendations(ctx)
		if rs[1].HaltedAt == nil || rs[1].HaltReason != "change c-1 failed" {
			t.Fatalf("halted %+v", rs[1])
		}
		put("node_exporter", "node-exporter1", "2:1.9.1-1.DBA") // set again: resumes
		if rs, _ = s.ListRecommendations(ctx); rs[1].HaltedAt != nil || rs[1].HaltReason != "" {
			t.Fatalf("resumed %+v", rs[1])
		}
		if err := s.DeleteRecommendation(ctx, "mysql", "mysql84"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteRecommendation(ctx, "mysql", "mysql84"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second delete %v", err)
		}
	})
}
