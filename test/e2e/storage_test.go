package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestBackupStorage drives backup locations through a real controller (docs/backup-redesign.md
// 8, 9): named storages, the copies of a backup as agents report them, copying a local backup
// to S3, deleting copies in S3 and by the agent, and restore plans picking a copy.
func TestBackupStorage(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	e.srv.SetBucket(s3.Store(t, "dba-backups"))
	archive := api.Storage{Name: "archive", Bucket: "dba-archive", Region: "us-east-1", Prefix: "dba/"}
	e.srv.SetStorageStore(archive, s3.Store(t, "dba-archive"))
	ag := e.enrolledClient(t, "db-s")
	other := e.enrolledClient(t, "db-t")
	inv := api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Version: "2:8.4.13-1.DBA", Managed: true, Active: true, Datadir: "/data/mysql/data"}},
		Packages: []api.InstalledPackage{{Name: "mysql", EVR: "2:8.4.13-1.DBA"}, {Name: "mysql-shell", EVR: "2:8.4.8-1.DBA"}}}
	if err := ag.PutInventory(e.ctx, inv); err != nil {
		t.Fatal(err)
	}
	if err := other.PutInventory(e.ctx, inv); err != nil {
		t.Fatal(err)
	}

	t.Run("named storages", func(t *testing.T) {
		if _, err := e.op.PutStorage(e.ctx, api.Storage{Name: "default", Bucket: "x", Region: "r"}); status(err) != http.StatusBadRequest {
			t.Fatalf("default: %v", err)
		}
		if _, err := e.op.PutStorage(e.ctx, api.Storage{Name: "bad", Bucket: "x", Region: "r", Prefix: "noslash"}); status(err) != http.StatusBadRequest {
			t.Fatalf("prefix: %v", err)
		}
		st, err := e.op.PutStorage(e.ctx, archive)
		if err != nil || st.UpdatedBy == "" {
			t.Fatalf("%+v %v", st, err)
		}
		all, err := e.op.ListStorages(e.ctx)
		if err != nil || len(all) != 2 || all[0].Name != "default" || !all[0].Builtin || all[1].Name != "archive" {
			t.Fatalf("%+v %v", all, err)
		}
	})

	t.Run("settings name a location and the agent gets the storage", func(t *testing.T) {
		p := api.DefaultBackupPolicy(api.EnvDev, api.EngineMySQL)
		p.Hostname, p.Enabled, p.Location, p.Storage = "db-s", true, api.LocationBoth, "nowhere"
		if _, err := e.op.PutBackupPolicy(e.ctx, p); status(err) != http.StatusBadRequest {
			t.Fatalf("unknown storage: %v", err)
		}
		p.Storage = "archive"
		if _, err := e.op.PutBackupPolicy(e.ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := ag.BackupPolicy(e.ctx, api.EngineMySQL)
		if err != nil || got.Location != api.LocationBoth || got.Resolved == nil || got.Resolved.Bucket != "dba-archive" || got.LocalPath != "/backup" {
			t.Fatalf("%+v %v", got, err)
		}
	})

	t.Run("a backup job carries its location", func(t *testing.T) {
		j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-s", Type: "backup",
			Params: json.RawMessage(`{"engine":"mysql","note":"local","location":"local","storage":"archive"}`)})
		if err != nil {
			t.Fatal(err)
		}
		var p api.BackupParams
		_ = json.Unmarshal(j.Params, &p)
		if p.Location != api.LocationLocal || p.Resolved != nil || p.Storage != "" {
			t.Fatalf("params %s", j.Params)
		}
		_, err = e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-s", Type: "backup",
			Params: json.RawMessage(`{"engine":"mysql","note":"bad","location":"local","local_path":"relative"}`)})
		if status(err) != http.StatusBadRequest {
			t.Fatalf("relative path: %v", err)
		}
	})

	now := time.Now().UTC()
	put := func(id string, at time.Time, copies []api.ManifestCopy) api.Manifest {
		t.Helper()
		m := api.Manifest{BackupID: id, Env: api.EnvDev, Hostname: "db-s", Engine: api.EngineMySQL, Tool: "mysqlsh", ServerVersion: "8.4.13",
			StartedAt: at, FinishedAt: at.Add(time.Minute), Prefix: "backups/dev/db-s/mysql/full/" + id + "/", Consistent: true,
			Kind: api.BackupAuto, Method: api.MethodLogical, Level: api.LevelFull, StoredBytes: 1000, Copies: copies}
		for _, c := range copies {
			if c.Location != api.LocationS3 {
				continue
			}
			bucket, key := "dba-backups", m.Prefix
			if c.Storage == "archive" {
				bucket, key = "dba-archive", "dba/"+m.Prefix
				m.Bucket = "dba-archive"
			}
			s3.Put(bucket, key+"manifest.json", []byte(`{}`), at)
			s3.Put(bucket, key+"@.json", []byte(`{}`), at)
		}
		if err := ag.PutBackup(e.ctx, api.Backup{ID: id, Status: api.BackupOK, Manifest: m}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	both := put("20261213T030000Z-aaaaaa", now.Add(-2*time.Hour), []api.ManifestCopy{{Location: api.LocationLocal, Path: "/backup"},
		{Location: api.LocationS3, Storage: "archive", Bucket: "dba-archive"}})
	local := put("20261214T030000Z-bbbbbb", now.Add(-time.Hour), []api.ManifestCopy{{Location: api.LocationLocal, Path: "/backup"}})

	t.Run("restore plans pick a copy", func(t *testing.T) {
		pl, err := e.op.RestorePlan(e.ctx, api.RestorePlanRequest{Hostname: "db-s", Restore: api.RestoreParams{BackupID: both.BackupID, Mode: api.RestoreInPlace}})
		if err != nil || !pl.OK || pl.Copy != "s3:archive" || pl.Params.Resolved == nil || !pl.Confirm {
			t.Fatalf("%+v %v", pl, err)
		}
		pl, _ = e.op.RestorePlan(e.ctx, api.RestorePlanRequest{Hostname: "db-t", Restore: api.RestoreParams{BackupID: local.BackupID, Mode: api.RestoreNewHost}})
		if pl.OK || pl.Copy != "local:/backup" {
			t.Fatalf("a local copy on another host: %+v", pl)
		}
		pl, _ = e.op.RestorePlan(e.ctx, api.RestorePlanRequest{Hostname: "db-s", Restore: api.RestoreParams{BackupID: local.BackupID, Mode: api.RestorePartial, Include: []string{"app"}}})
		if !pl.OK || pl.Params.Location != api.LocationLocal || pl.Params.LocalPath != "/backup" {
			t.Fatalf("local on its own host: %+v", pl)
		}
		until := now.Add(-30 * time.Minute)
		pl, _ = e.op.RestorePlan(e.ctx, api.RestorePlanRequest{Hostname: "db-s", Restore: api.RestoreParams{BackupID: local.BackupID, Mode: api.RestoreInPlace, Until: &until}})
		if pl.OK {
			t.Fatalf("PITR without logs: %+v", pl)
		}
	})

	t.Run("copying a local backup to S3", func(t *testing.T) {
		j, err := e.op.CopyBackup(e.ctx, local.BackupID, "")
		if err != nil || j.Type != "backup_copy" {
			t.Fatalf("%+v %v", j, err)
		}
		var p api.BackupCopyParams
		if json.Unmarshal(j.Params, &p) != nil || p.Path != "/backup" || p.Engine != api.EngineMySQL || p.Resolved != nil {
			t.Fatalf("params %s", j.Params)
		}
		if _, err := e.op.CopyBackup(e.ctx, both.BackupID, "archive"); status(err) != http.StatusBadRequest {
			t.Fatalf("already there: %v", err)
		}
		// the agent reports the copy from its local manifest (which knows only the local copy)
		m := local
		m.Copies = append(m.Copies, api.ManifestCopy{Location: api.LocationS3, Bucket: "dba-backups"})
		s3.Put("dba-backups", m.Prefix+"manifest.json", []byte(`{}`), now)
		if err := ag.PutBackup(e.ctx, api.Backup{ID: m.BackupID, Status: api.BackupOK, Manifest: m}); err != nil {
			t.Fatal(err)
		}
		b, _ := e.op.GetBackup(e.ctx, local.BackupID)
		if b.Manifest.LocationOf() != api.LocationBoth {
			t.Fatalf("copies %+v", b.Manifest.Copies)
		}
	})

	t.Run("an agent pruning its local copy keeps the S3 one", func(t *testing.T) {
		m := both
		at := now
		m.Copies = []api.ManifestCopy{{Location: api.LocationLocal, Path: "/backup", DeletedAt: &at, DeletedBy: "dba-agent"}}
		if err := ag.PutBackup(e.ctx, api.Backup{ID: m.BackupID, Status: api.BackupOK, Manifest: m}); err != nil {
			t.Fatal(err)
		}
		b, _ := e.op.GetBackup(e.ctx, both.BackupID)
		if b.Status != api.BackupOK || b.Manifest.LocationOf() != api.LocationS3 {
			t.Fatalf("%s %+v", b.Status, b.Manifest.Copies)
		}
	})

	t.Run("a storage holding backups cannot go", func(t *testing.T) {
		if err := e.op.DeleteStorage(e.ctx, "archive"); status(err) != http.StatusConflict {
			t.Fatalf("%v", err)
		}
	})

	t.Run("deleting a backup: S3 by the controller, local by the agent", func(t *testing.T) {
		b, err := e.op.DeleteBackup(e.ctx, local.BackupID)
		if err != nil || b.Status != api.BackupOK || b.Manifest.HasLive(api.LocationS3) || !b.Manifest.HasLive(api.LocationLocal) {
			t.Fatalf("%+v %v", b, err)
		}
		for _, k := range s3.Keys("dba-backups", "") {
			if strings.Contains(k, local.BackupID) {
				t.Fatalf("%s still in the bucket", k)
			}
		}
		jobs, err := e.op.ListJobs(e.ctx, opclient.JobQuery{Host: "db-s"})
		if err != nil {
			t.Fatal(err)
		}
		var del *api.Job
		for i := range jobs {
			if jobs[i].Type == "backup_delete" {
				del = &jobs[i]
			}
		}
		if del == nil {
			t.Fatal("no backup_delete job")
		}
		var p api.BackupDeleteParams
		if json.Unmarshal(del.Params, &p) != nil || len(p.Backups) != 1 || p.Backups[0].Path != "/backup" || p.By == "" {
			t.Fatalf("params %s", del.Params)
		}
		// the agent deletes and reports
		m := b.Manifest
		at := time.Now().UTC()
		m.Copies = []api.ManifestCopy{{Location: api.LocationLocal, Path: "/backup", DeletedAt: &at, DeletedBy: p.By}}
		if err := ag.PutBackup(e.ctx, api.Backup{ID: m.BackupID, Status: api.BackupOK, Manifest: m}); err != nil {
			t.Fatal(err)
		}
		b, _ = e.op.GetBackup(e.ctx, local.BackupID)
		if b.Status != api.BackupDeleted || b.DeletedBy != p.By {
			t.Fatalf("%s by %q", b.Status, b.DeletedBy)
		}
	})
}
