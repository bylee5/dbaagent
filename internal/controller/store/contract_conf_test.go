package store

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractConfPolicies(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, err := s.GetConfPolicy(ctx, "db1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unset: %v", err)
		}
		p := api.ConfPolicy{Env: api.EnvProd, Hostname: "db1", Enabled: true, IntervalMin: 10, KeepDays: 30, KeepMin: 3,
			Notify: api.ConfNotifyOff, Off: []string{"datadog-agent"}, ExtraPaths: []string{"/etc/my.cnf.d/*.cnf"}, ExtraKeys: []string{"dsn"},
			Files:    []api.ConfFileRule{{Path: "/etc/dba-agent/agent.yaml", Off: true}, {Path: "/etc/mysql/my.cnf", Notify: api.ConfNotifyWarning, KeepDays: 90, KeepMin: 20}},
			Location: api.LocationBoth, Storage: "archive", LocalPath: "/data/conf", LocalKeep: 5, LocalMaxMB: 200,
			UpdatedBy: "alice", UpdatedAt: t0}
		if err := s.PutConfPolicy(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetConfPolicy(ctx, "db1")
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("get %+v %v", got, err)
		}
		p.Enabled, p.Off, p.ExtraPaths, p.ExtraKeys, p.Files = false, nil, nil, nil, []api.ConfFileRule{}
		_ = s.PutConfPolicy(ctx, p)
		if got, _ := s.GetConfPolicy(ctx, "db1"); got.Off != nil || got.ExtraPaths != nil || got.ExtraKeys != nil || got.Files != nil {
			t.Fatalf("cleared %+v", got)
		}
		_ = s.PutConfPolicy(ctx, api.ConfPolicy{Env: api.EnvDev, Hostname: "db0", IntervalMin: 5, KeepDays: 400, KeepMin: 10, UpdatedBy: "bob", UpdatedAt: t0})
		list, err := s.ListConfPolicies(ctx)
		if err != nil || len(list) != 2 || list[0].Hostname != "db0" || list[1].Enabled {
			t.Fatalf("list %+v %v", list, err)
		}
	})
}

func TestContractConfCopiesAndSets(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		p := "backups/prod/db1/mysql/config/my.cnf/history/"
		mk := func(key, kind, set string, at time.Time) api.ConfCopy {
			return api.ConfCopy{Key: p + key, Env: api.EnvProd, Hostname: "db1", Engine: "mysql", Package: "mysql", Path: "/etc/mysql/my.cnf",
				Kind: kind, SetID: set, Change: api.ConfigModified, SHA256: "ab", DetectedAt: at, Location: api.LocationS3, Bytes: 1234}
		}
		for _, c := range []api.ConfCopy{mk("a.json", api.ConfAuto, "", t0), mk("b.json", api.ConfManual, "cb-1", t0.Add(time.Hour)),
			mk("c.json", api.ConfAuto, "", t0.Add(2*time.Hour))} {
			if err := s.PutConfCopy(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		other := mk("x.json", api.ConfAuto, "", t0)
		other.Hostname = "db2"
		_ = s.PutConfCopy(ctx, other)
		got, err := s.ListConfCopies(ctx, ConfCopyFilter{Hostname: "db1"})
		if err != nil || len(got) != 3 || got[0].Key != p+"c.json" || got[2].Key != p+"a.json" {
			t.Fatalf("list %+v %v", got, err)
		}
		if got[0] != mk("c.json", api.ConfAuto, "", t0.Add(2*time.Hour)) {
			t.Fatalf("round trip %+v", got[0])
		}
		if got, _ := s.ListConfCopies(ctx, ConfCopyFilter{SetID: "cb-1"}); len(got) != 1 || got[0].Kind != api.ConfManual {
			t.Fatalf("by set %+v", got)
		}
		ex := mk("e.json", api.ConfAuto, "", t0)
		ex.Key, ex.Engine, ex.Package, ex.Path = "backups/prod/db1/conf/mysqld-exporter/etc%2Fmysqld-exporter%2Fmy.cnf/history/e.json", "", "mysqld-exporter", "/etc/mysqld-exporter/my.cnf"
		_ = s.PutConfCopy(ctx, ex)
		if got, _ := s.ListConfCopies(ctx, ConfCopyFilter{Hostname: "db1", Path: ex.Path}); len(got) != 1 || got[0] != ex {
			t.Fatalf("by path %+v", got)
		}
		if got, _ := s.ListConfCopies(ctx, ConfCopyFilter{Hostname: "db1", Limit: 1, All: true}); len(got) != 4 {
			t.Fatalf("all %+v", got)
		}
		_ = s.MarkConfCopiesDeleted(ctx, []string{ex.Key}, t0)
		if err := s.MarkConfCopiesDeleted(ctx, []string{p + "a.json", "unknown"}, t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
		live, _ := s.ListConfCopies(ctx, ConfCopyFilter{Hostname: "db1", Live: true})
		all, _ := s.ListConfCopies(ctx, ConfCopyFilter{Hostname: "db1", Kind: api.ConfAuto})
		if len(live) != 2 || len(all) != 3 || all[1].Key != p+"a.json" || all[1].DeletedAt == nil || !all[1].DeletedAt.Equal(t0.Add(3*time.Hour)) {
			t.Fatalf("live %+v all %+v", live, all)
		}

		cs := api.ConfSet{ID: "cb-1", Env: api.EnvProd, Hostname: "db1", Note: "before tuning", JobID: "j-1", CreatedBy: "alice", CreatedAt: t0}
		if err := s.CreateConfSet(ctx, cs); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateConfSet(ctx, cs); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate: %v", err)
		}
		_ = s.CreateConfSet(ctx, api.ConfSet{ID: "cb-2", Env: api.EnvDev, Hostname: "db9", Note: "n", CreatedBy: "bob", CreatedAt: t0.Add(time.Hour)})
		if got, err := s.GetConfSet(ctx, "cb-1"); err != nil || got.Note != "before tuning" || got.JobID != "j-1" || !got.CreatedAt.Equal(t0) {
			t.Fatalf("get %+v %v", got, err)
		}
		if list, _ := s.ListConfSets(ctx, ConfSetFilter{}); len(list) != 2 || list[0].ID != "cb-2" {
			t.Fatalf("list %+v", list)
		}
		if err := s.MarkConfSetDeleted(ctx, "cb-1", "carol", t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkConfSetDeleted(ctx, "cb-1", "carol", t0.Add(time.Hour)); !errors.Is(err, ErrConflict) {
			t.Fatalf("twice: %v", err)
		}
		if err := s.MarkConfSetDeleted(ctx, "nope", "carol", t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		if list, _ := s.ListConfSets(ctx, ConfSetFilter{Hostname: "db1", Live: true}); len(list) != 0 {
			t.Fatalf("live %+v", list)
		}
		if got, _ := s.GetConfSet(ctx, "cb-1"); got.DeletedBy != "carol" || got.DeletedAt == nil {
			t.Fatalf("deleted %+v", got)
		}
	})
}

func TestContractConfCopyLocations(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		p := "backups/dev/db1/conf/_extra/etc%2Fa.conf/history/"
		snap := &api.ConfigSnapshot{Path: "/etc/a.conf", Content: "x=1\n", SHA256: "ab", Key: p + "l.json", DetectedAt: t0}
		mk := func(key, loc string, sn *api.ConfigSnapshot) api.ConfCopy {
			return api.ConfCopy{Key: p + key, Env: api.EnvDev, Hostname: "db1", Package: "_extra", Path: "/etc/a.conf", Kind: api.ConfAuto,
				Change: api.ConfigModified, SHA256: "ab", DetectedAt: t0, Location: loc, LocalPath: "/backup/conf", Storage: "archive", Snapshot: sn}
		}
		for _, c := range []api.ConfCopy{mk("l.json", api.LocationLocal, snap), mk("b.json", api.LocationBoth, nil), mk("s.json", api.LocationS3, nil)} {
			if err := s.PutConfCopy(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		old := mk("o.json", "", nil) // recorded before locations
		old.Storage, old.LocalPath = "", ""
		_ = s.PutConfCopy(ctx, old)
		got, err := s.GetConfCopy(ctx, p+"l.json")
		if err != nil || got.Location != api.LocationLocal || got.LocalPath != "/backup/conf" || got.Snapshot == nil || got.Snapshot.Content != "x=1\n" {
			t.Fatalf("local %+v %v", got, err)
		}
		if got, _ := s.GetConfCopy(ctx, p+"o.json"); got.Location != api.LocationS3 || got.Snapshot != nil {
			t.Fatalf("old %+v", got)
		}
		if _, err := s.GetConfCopy(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		if got, _ := s.ListConfCopies(ctx, ConfCopyFilter{Hostname: "db1", Local: true}); len(got) != 2 {
			t.Fatalf("local copies %+v", got)
		}
		// the local copies go: the local one is deleted, the one at both is kept in S3
		if err := s.MarkConfCopiesGone(ctx, []string{p + "l.json", p + "b.json", p + "s.json", "unknown"}, api.LocationLocal, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		l, _ := s.GetConfCopy(ctx, p+"l.json")
		b, _ := s.GetConfCopy(ctx, p+"b.json")
		sc, _ := s.GetConfCopy(ctx, p+"s.json")
		if l.DeletedAt == nil || l.Snapshot != nil || b.DeletedAt != nil || b.Location != api.LocationS3 || sc.DeletedAt != nil || sc.Location != api.LocationS3 {
			t.Fatalf("local gone: %+v %+v %+v", l, b, sc)
		}
		// then the S3 ones
		_ = s.PutConfCopy(ctx, mk("b2.json", api.LocationBoth, nil))
		_ = s.MarkConfCopiesGone(ctx, []string{p + "b.json", p + "b2.json"}, api.LocationS3, t0.Add(2*time.Hour))
		b, _ = s.GetConfCopy(ctx, p+"b.json")
		b2, _ := s.GetConfCopy(ctx, p+"b2.json")
		if b.DeletedAt == nil || !b.DeletedAt.Equal(t0.Add(2*time.Hour)) || b2.DeletedAt != nil || b2.Location != api.LocationLocal {
			t.Fatalf("s3 gone: %+v %+v", b, b2)
		}
	})
}

// TestMigrationConfPolicySeed runs migration 0018's last statement against agents that reported
// engines before conf backup existed: they keep their history (policy on), others get no row.
func TestMigrationConfPolicySeed(t *testing.T) {
	dsn := os.Getenv("DBA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("DBA_TEST_MYSQL_DSN not set")
	}
	m := newTestMySQL(t, dsn)
	for _, a := range []api.Agent{
		{ID: "a1", Hostname: "db-old", Env: api.EnvProd, CertSerial: "s1", EnrolledAt: t0},
		{ID: "a2", Hostname: "db-plain", Env: api.EnvDev, CertSerial: "s2", EnrolledAt: t0},
	} {
		if err := m.UpsertAgent(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SetInventory(ctx, "a1", api.Inventory{Instances: []api.Instance{{Engine: "mysql"}, {Engine: "mongodb"}}}, t0); err != nil {
		t.Fatal(err)
	}
	if err := m.SetInventory(ctx, "a2", api.Inventory{}, t0); err != nil {
		t.Fatal(err)
	}
	raw, err := migrationFS.ReadFile("migrations/0018_conf_backup.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmt := string(raw)[strings.LastIndex(string(raw), "INSERT INTO conf_policies"):]
	if _, err := m.db.ExecContext(ctx, strings.TrimSuffix(strings.TrimSpace(stmt), ";")); err != nil {
		t.Fatal(err)
	}
	ps, err := m.ListConfPolicies(ctx)
	if err != nil || len(ps) != 1 {
		t.Fatalf("%+v %v", ps, err)
	}
	if p := ps[0]; p.Hostname != "db-old" || p.Env != api.EnvProd || !p.Enabled || p.IntervalMin != 5 || p.KeepDays != 400 || p.KeepMin != 10 || p.UpdatedBy != "migration" {
		t.Fatalf("%+v", p)
	}
}
