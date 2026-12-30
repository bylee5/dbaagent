package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
)

// TestLocalCap drives the local size caps through a real controller (docs/backup-redesign.md 8.3,
// docs/conf-backup-redesign.md 9): the policy fields, the alert of local backups over
// local_max_gb, and the file copies past local_max_mb going by a conf_delete job.
func TestLocalCap(t *testing.T) {
	e := startController(t)
	ag := e.enrolledClient(t, "db-cap")

	t.Run("backup policy: local_max_gb", func(t *testing.T) {
		p := api.DefaultBackupPolicy(api.EnvDev, api.EngineMySQL)
		p.Hostname, p.Enabled, p.Location, p.LocalMaxGB = "db-cap", true, api.LocationLocal, -1
		if _, err := e.op.PutBackupPolicy(e.ctx, p); status(err) != http.StatusBadRequest {
			t.Fatalf("negative: %v", err)
		}
		p.LocalMaxGB = 1
		if got, err := e.op.PutBackupPolicy(e.ctx, p); err != nil || got.LocalMaxGB != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		if eff, _ := e.op.EffectiveBackupPolicy(e.ctx, "db-cap", api.EngineMySQL); eff.LocalMaxGB != 1 {
			t.Fatalf("effective %+v", eff)
		}
	})

	t.Run("local backups over local_max_gb are alerted once", func(t *testing.T) {
		now := time.Now().UTC()
		for i, id := range []string{"20261220T010000Z-aaaaa1", "20261220T020000Z-aaaaa2"} {
			const gb = 1
			at := now.Add(time.Duration(i-2) * time.Hour)
			m := api.Manifest{BackupID: id, Env: api.EnvDev, Hostname: "db-cap", Engine: api.EngineMySQL, Tool: "mysqlsh",
				StartedAt: at, FinishedAt: at.Add(time.Minute), Prefix: "backups/dev/db-cap/mysql/full/" + id + "/",
				Consistent: true, Kind: api.BackupAuto, Method: api.MethodLogical, Level: api.LevelFull, StoredBytes: gb << 30,
				Copies: []api.ManifestCopy{{Location: api.LocationLocal, Path: api.DefaultLocalPath}}}
			if err := ag.PutBackup(e.ctx, api.Backup{ID: id, Status: api.BackupOK, Manifest: m}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.srv.RetentionPass(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.alerts.wait(t, "로컬 DB백업이 용량 상한을 넘었습니다.\n서버: db-cap (mysql)\n사용: 2.0 GiB (/backup)\n상한: local_max_gb 1")
		if _, err := e.srv.RetentionPass(e.ctx); err != nil {
			t.Fatal(err)
		}
		if n := e.alerts.count("상한: local_max_gb"); n != 1 {
			t.Fatalf("%d alerts", n)
		}
	})

	const path = "/etc/node-exporter/node-exporter.env"
	t.Run("conf policy: local_max_mb", func(t *testing.T) {
		apply := func(p api.ConfPolicy, fields ...string) error {
			_, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-cap"}, Policy: p, Fields: fields})
			return err
		}
		if err := apply(api.ConfPolicy{Location: api.LocationLocal, LocalMaxMB: -5}, "location", "local_max_mb"); status(err) != http.StatusBadRequest {
			t.Fatalf("negative: %v", err)
		}
		if err := apply(api.ConfPolicy{Enabled: true, Location: api.LocationLocal, LocalPath: "/data/conf", LocalKeep: 100, LocalMaxMB: 1},
			"enabled", "location", "local_path", "local_keep", "local_max_mb"); err != nil {
			t.Fatal(err)
		}
		p, err := ag.ConfPolicy(e.ctx)
		if err != nil || p.LocalMaxMB != 1 || p.LocalKeep != 100 {
			t.Fatalf("agent view %+v %v", p, err)
		}
	})

	t.Run("local file copies past local_max_mb go, oldest first", func(t *testing.T) {
		t0 := time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)
		prefix := configfile.FilePrefix("dev", "db-cap", "node-exporter", path, "")
		var keys []string
		for i := 0; i < 5; i++ { // 5 copies of 400 KiB: 2000 KiB, the cap is 1024 KiB
			at := t0.Add(time.Duration(i) * time.Hour)
			content := "A=" + string(rune('1'+i)) + "\n"
			snap := api.ConfigSnapshot{Path: path, Package: "node-exporter", Format: catalog.FormatEnv, Content: content,
				SHA256: configfile.SHA256(content), DetectedAt: at, CheckedAt: at, Change: api.ConfigModified}
			snap.Key = configfile.HistoryKey(prefix, at, snap.SHA256)
			ch := api.ConfigChange{Path: path, Package: "node-exporter", Format: catalog.FormatEnv, Change: api.ConfigModified,
				NewKey: snap.Key, SHA256: snap.SHA256, DetectedAt: at, Location: api.LocationLocal, LocalPath: "/data/conf",
				Copy: &snap, Bytes: 400 << 10}
			if i == 0 {
				ch.Change, snap.Change = api.ConfigInitial, api.ConfigInitial
			} else {
				ch.OldKey = keys[i-1]
			}
			if err := ag.PostConfigChange(e.ctx, ch); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, snap.Key)
		}
		if _, err := e.srv.RetentionPass(e.ctx); err != nil {
			t.Fatal(err)
		}
		j, err := ag.NextJob(e.ctx, time.Second)
		if err != nil || j == nil || j.Type != "conf_delete" {
			t.Fatalf("job %+v %v", j, err)
		}
		var p api.ConfDeleteParams
		_ = json.Unmarshal(j.Params, &p)
		// local_keep 100 deletes nothing; the cap takes the 3 oldest (800 KiB left)
		if len(p.Copies) != 3 || p.Copies[0].Key != keys[0] || p.Copies[2].Key != keys[2] || p.Copies[0].Dir != "/data/conf" {
			t.Fatalf("params %+v", p)
		}
		if e.alerts.count("상한: local_max_mb") != 0 {
			t.Fatal("under the cap after the deletes: no alert")
		}

		// a newest copy larger than the cap stays: the server is alerted once
		at := t0.Add(5 * time.Hour)
		snap := api.ConfigSnapshot{Path: path, Package: "node-exporter", Format: catalog.FormatEnv, Content: "A=big\n",
			SHA256: configfile.SHA256("A=big\n"), DetectedAt: at, CheckedAt: at, Change: api.ConfigModified}
		snap.Key = configfile.HistoryKey(prefix, at, snap.SHA256)
		if err := ag.PostConfigChange(e.ctx, api.ConfigChange{Path: path, Package: "node-exporter", Format: catalog.FormatEnv,
			Change: api.ConfigModified, OldKey: keys[4], NewKey: snap.Key, SHA256: snap.SHA256, DetectedAt: at,
			Location: api.LocationLocal, LocalPath: "/data/conf", Copy: &snap, Bytes: 3 << 20}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := e.srv.RetentionPass(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		e.alerts.wait(t, "로컬 파일백업 사본이 용량 상한을 넘었습니다.\n서버: db-cap\n사용: 3.0 MiB (/data/conf)\n상한: local_max_mb 1")
		if n := e.alerts.count("상한: local_max_mb"); n != 1 {
			t.Fatalf("%d alerts", n)
		}
	})
}
