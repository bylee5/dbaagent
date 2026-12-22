package e2e

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestBackupKinds drives the backup redesign's first stage (docs/backup-redesign.md 3, 7)
// through a real controller: settings per server and off by default, manual backups with a
// note that retention leaves alone, and deleting a backup by hand.
func TestBackupKinds(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	bucket := s3.Store(t, "dba-backups")
	e.srv.SetBucket(bucket)
	ag := e.enrolledClient(t, "db-k")

	t.Run("a server's settings start off", func(t *testing.T) {
		p, err := e.op.EffectiveBackupPolicy(e.ctx, "db-k", api.EngineMySQL)
		if err != nil || p.Enabled || p.PITR || p.Hostname != "db-k" || p.Method != api.MethodLogical || p.UpdatedBy != "" {
			t.Fatalf("%+v %v", p, err)
		}
	})

	t.Run("settings are per server", func(t *testing.T) {
		p := api.DefaultBackupPolicy(api.EnvDev, api.EngineMySQL)
		if _, err := e.op.PutBackupPolicy(e.ctx, p); status(err) != http.StatusBadRequest {
			t.Fatalf("env-wide settings: %v", err)
		}
		p.Hostname = "db-nowhere"
		if _, err := e.op.PutBackupPolicy(e.ctx, p); status(err) != http.StatusNotFound {
			t.Fatalf("unknown host: %v", err)
		}
		p.Hostname, p.Method, p.Engine = "db-k", api.MethodPhysical, api.EngineMongoDB
		if _, err := e.op.PutBackupPolicy(e.ctx, p); status(err) != http.StatusBadRequest {
			t.Fatalf("physical MongoDB: %v", err)
		}
		p.Engine = api.EngineMySQL
		p.Method, p.Enabled, p.PITR, p.Retention = api.MethodLogical, true, true, api.Retention{Daily: 1}
		got, err := e.op.PutBackupPolicy(e.ctx, p)
		if err != nil || !got.Enabled || !got.PITR || got.UpdatedBy == "" {
			t.Fatalf("%+v %v", got, err)
		}
		if eff, _ := e.op.EffectiveBackupPolicy(e.ctx, "db-k", api.EngineMySQL); !eff.PITR || eff.Retention.Daily != 1 {
			t.Fatalf("effective %+v", eff)
		}
	})

	t.Run("a manual backup is always full", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-k", Type: "backup",
			Params: json.RawMessage(`{"engine":"mysql","note":"x","method":"physical","level":"incremental"}`)})
		if status(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "always full") {
			t.Fatalf("incremental: %v", err)
		}
	})

	t.Run("a manual backup needs a note", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-k", Type: "backup", Params: json.RawMessage(`{"engine":"mysql"}`)})
		if status(err) != http.StatusBadRequest {
			t.Fatalf("no note: %v", err)
		}
		_, err = e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-k", Type: "backup", Params: json.RawMessage(`{"engine":"mysql","note":"x","kind":"auto"}`)})
		if err != nil {
			t.Fatal(err)
		}
	})

	// two days of automatic backups and an older manual one
	j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-k", Type: "backup",
		Params: json.RawMessage(`{"engine":"mysql","note":"before the schema change"}`)})
	if err != nil {
		t.Fatal(err)
	}
	var jp api.BackupParams
	if err := json.Unmarshal(j.Params, &jp); err != nil || jp.Kind != api.BackupManual {
		t.Fatalf("job params %s: %v", j.Params, err)
	}
	day := 24 * time.Hour
	now := time.Now().UTC()
	put := func(id string, at time.Time, kind, jobID string) {
		t.Helper()
		m := api.Manifest{BackupID: id, Env: api.EnvDev, Hostname: "db-k", Engine: api.EngineMySQL, Tool: "mysqlsh",
			StartedAt: at, FinishedAt: at.Add(time.Minute), Bucket: "dba-backups", Prefix: "backups/dev/db-k/mysql/full/" + id + "/",
			Consistent: true, Kind: kind, Method: api.MethodLogical, Level: api.LevelFull}
		if kind == api.BackupManual {
			m.Note = jp.Note
		}
		s3.Put("dba-backups", m.Prefix+"manifest.json", []byte(`{}`), at)
		s3.Put("dba-backups", m.Prefix+"@.json", []byte(`{}`), at)
		if err := ag.PutBackup(e.ctx, api.Backup{ID: id, Status: api.BackupOK, JobID: jobID, Manifest: m}); err != nil {
			t.Fatal(err)
		}
	}
	put("20261210T030000Z-aaaaaa", now.Add(-5*day), api.BackupManual, j.ID)
	put("20261211T030000Z-bbbbbb", now.Add(-3*day), api.BackupAuto, "")
	put("20261212T030000Z-cccccc", now.Add(-2*day), "", "") // an older agent: no kind, auto
	put("20261213T030000Z-dddddd", now.Add(-1*day), api.BackupAuto, "")

	t.Run("an agent cannot record a manual backup without a job", func(t *testing.T) {
		m := api.Manifest{BackupID: "20261214T030000Z-eeeeee", Env: api.EnvDev, Hostname: "db-k", Engine: api.EngineMySQL,
			Prefix: "backups/dev/db-k/mysql/full/20261214T030000Z-eeeeee/", Kind: api.BackupManual}
		if err := ag.PutBackup(e.ctx, api.Backup{ID: m.BackupID, Status: api.BackupOK, Manifest: m}); err == nil {
			t.Fatal("accepted")
		}
	})

	t.Run("the manual backup records who and why", func(t *testing.T) {
		b, err := e.op.GetBackup(e.ctx, "20261210T030000Z-aaaaaa")
		if err != nil || b.Kind != api.BackupManual || b.CreatedBy != j.CreatedBy || b.Manifest.Note != "before the schema change" {
			t.Fatalf("%+v %v", b, err)
		}
		bs, err := e.op.ListBackups(e.ctx, opclient.BackupQuery{Host: "db-k", Kind: api.BackupManual})
		if err != nil || len(bs) != 1 {
			t.Fatalf("manual: %d %v", len(bs), err)
		}
		bs, _ = e.op.ListBackups(e.ctx, opclient.BackupQuery{Host: "db-k", Kind: api.BackupAuto})
		if len(bs) != 3 {
			t.Fatalf("auto: %d", len(bs))
		}
	})

	t.Run("web: the 전체 · 자동 · 수동 buttons", func(t *testing.T) {
		base := e.startWeb(t)
		w := e.newWebClient(t, base)
		u, _ := url.Parse(base)
		w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "tester"), Path: "/"}})
		w.get("/backups?host=db-k&kind=manual")
		w.expect(200, "/backups", `aria-current="page">수동 <span class="count">1</span>`)
		if !strings.Contains(w.body, `>전체 <span class="count">4</span>`) || !strings.Contains(w.body, `>자동 <span class="count">3</span>`) ||
			!strings.Contains(w.body, "20261210T030000Z-aaaaaa") || strings.Contains(w.body, "20261211T030000Z-bbbbbb") ||
			!strings.Contains(w.body, `name="kind" value="manual"`) || strings.Contains(w.body, `<legend class="fh">종류</legend>`) {
			t.Fatalf("%.4000s", w.body)
		}
		// 배포 and 실행이력 are buttons in the 패키지 menu, not menus of their own
		for page, btn := range map[string]string{"/packages": "목록", "/changes": "배포", "/jobs": "실행이력"} {
			w.get(page)
			w.expect(200, page, `aria-current="page">`+btn+`</a>`)
			if !strings.Contains(w.body, `href="/packages" class="on" aria-current="page">패키지</a>`) ||
				strings.Contains(w.body, `href="/changes">변경</a>`) || strings.Contains(w.body, `href="/jobs">Job</a>`) {
				t.Fatalf("%s: %.3000s", page, w.body)
			}
		}
	})

	t.Run("retention deletes automatic backups only", func(t *testing.T) {
		st, err := e.srv.RetentionPass(e.ctx)
		if err != nil || st.Backups != 2 {
			t.Fatalf("%+v %v", st, err)
		}
		for id, want := range map[string]string{"20261210T030000Z-aaaaaa": api.BackupOK, "20261211T030000Z-bbbbbb": api.BackupDeleted,
			"20261212T030000Z-cccccc": api.BackupDeleted, "20261213T030000Z-dddddd": api.BackupOK} {
			if b, _ := e.op.GetBackup(e.ctx, id); b.Status != want {
				t.Errorf("%s: %s, want %s", id, b.Status, want)
			}
		}
		if b, _ := e.op.GetBackup(e.ctx, "20261211T030000Z-bbbbbb"); b.DeletedBy != "dba-controller" {
			t.Errorf("deleted by %q", b.DeletedBy)
		}
	})

	t.Run("deleting a manual backup by hand", func(t *testing.T) {
		b, err := e.op.DeleteBackup(e.ctx, "20261210T030000Z-aaaaaa")
		if err != nil || b.Status != api.BackupDeleted || b.DeletedBy == "" || b.DeletedBy == "dba-controller" {
			t.Fatalf("%+v %v", b, err)
		}
		if n := len(s3.Keys("dba-backups", "backups/dev/db-k/mysql/full/20261210T030000Z-aaaaaa/")); n != 0 {
			t.Fatalf("%d objects left", n)
		}
		if _, err := e.op.DeleteBackup(e.ctx, "20261210T030000Z-aaaaaa"); status(err) != http.StatusConflict {
			t.Fatalf("twice: %v", err)
		}
	})

	t.Run("resetting the settings turns everything off", func(t *testing.T) {
		if err := e.op.DeleteBackupPolicy(e.ctx, "dev", "db-k", api.EngineMySQL); err != nil {
			t.Fatal(err)
		}
		if p, _ := e.op.EffectiveBackupPolicy(e.ctx, "db-k", api.EngineMySQL); p.Enabled || p.PITR {
			t.Fatalf("%+v", p)
		}
	})
}

// status is the HTTP status of an operator API error, 0 for nil or another error.
func status(err error) int {
	var oe *opclient.Error
	if errors.As(err, &oe) {
		return oe.Status
	}
	return 0
}
