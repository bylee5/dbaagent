package e2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestConfigHistory drives the config history (DESIGN 8.2) through a real controller and an
// in-memory bucket: the agent's watcher records copies and reports changes, the controller
// diffs them for Slack and serves dbactl config, and retention keeps the newest copy.
func TestConfigHistory(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	bucket := s3.Store(t, "dba-backups")
	e.srv.SetBucket(bucket)
	ag := e.enrolledClient(t, "db-c")

	dir := t.TempDir()
	path := filepath.Join(dir, "my.cnf")
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	var reportErr error
	w := &configwatch.Watcher{
		Files:     []configwatch.File{{Engine: api.EngineMySQL, Path: path}},
		Bucket:    func(context.Context) (*s3store.Store, error) { return bucket, nil },
		Env:       api.EnvDev,
		Host:      "db-c",
		StateFile: filepath.Join(dir, "config-watch.json"),
		Report:    func(ch api.ConfigChange) { reportErr = ag.PostConfigChange(e.ctx, ch) },
		Now:       func() time.Time { return now },
		Log:       logger(),
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := func() configwatch.Ref {
		t.Helper()
		r, err := w.Check(e.ctx, api.EngineMySQL)
		if err != nil || reportErr != nil {
			t.Fatal(err, reportErr)
		}
		return r
	}
	q := opclient.ConfigQuery{Host: "db-c", Engine: api.EngineMySQL}

	write("[mysqld]\nmax_connections = 151\n[client]\npassword = topsecret\n")
	first := check()
	if n := len(e.alerts.all()); n != 0 {
		t.Fatalf("the first copy is no news: %d alerts", n)
	}

	now = now.Add(5 * time.Minute)
	write("[mysqld]\nmax_connections = 500\nslow_query_log = ON\n[client]\npassword = topsecret\n")
	check()
	ev := e.alerts.wait(t, " (수정, 직접, ")
	if !strings.Contains(ev.Text, "서버: db-c\n파일: "+path) || !strings.Contains(ev.Text, "2 options: ~ [mysqld] max_connections=151→500, + [mysqld] slow_query_log=ON") ||
		ev.Severity != "info" || strings.Contains(ev.Text, "topsecret") {
		t.Fatalf("%+v", ev)
	}

	now = now.Add(5 * time.Minute)
	release := w.Hold(e.ctx, api.EngineMySQL, "j-cfg")
	write("[mysqld]\nmax_connections = 500\n[client]\npassword = topsecret\n")
	before := len(e.alerts.all())
	release()
	// a job's change goes to the audit log, not to Slack (docs/conf-backup-redesign.md 5.1)
	audits, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Action: "config.changed", Target: "db-c"})
	if err != nil || len(audits) != 3 || !strings.Contains(string(audits[0].Params), `"summary":"1 option: - [mysqld] slow_query_log"`) ||
		!strings.Contains(string(audits[0].Params), `"job_id":"j-cfg"`) {
		t.Fatalf("audit %d %v: %s", len(audits), err, audits[0].Params)
	}
	if len(e.alerts.all()) != before {
		t.Fatalf("a job's change went to Slack: %+v", e.alerts.all()[before:])
	}

	t.Run("a change delivered twice is reported once", func(t *testing.T) {
		before := len(e.alerts.all())
		hist, _ := e.op.ConfigHistory(e.ctx, q)
		last := hist[len(hist)-1]
		ch := api.ConfigChange{Engine: api.EngineMySQL, Path: path, Change: api.ConfigModified,
			OldKey: hist[1].Key, NewKey: last.Key, SHA256: last.SHA256, JobID: "j-cfg", DetectedAt: last.DetectedAt}
		if err := ag.PostConfigChange(e.ctx, ch); err != nil {
			t.Fatal(err)
		}
		if len(e.alerts.all()) != before {
			t.Fatal("reported twice")
		}
		ch.NewKey = "backups/dev/other-host/mysql/config/my.cnf/history/x.json"
		if err := ag.PostConfigChange(e.ctx, ch); err == nil || !strings.Contains(err.Error(), "400 keys outside") {
			t.Fatalf("another host's key: %v", err)
		}
	})

	t.Run("history, show and diff", func(t *testing.T) {
		hist, err := e.op.ConfigHistory(e.ctx, q)
		if err != nil || len(hist) != 3 || hist[0].Change != api.ConfigInitial || hist[2].JobID != "j-cfg" || hist[1].JobID != "" {
			t.Fatalf("%+v %v", hist, err)
		}
		sq := q
		sq.Since = "2026-12-10T03:05:00Z"
		if h, _ := e.op.ConfigHistory(e.ctx, sq); len(h) != 2 {
			t.Fatalf("since: %+v", h)
		}

		cur, err := e.op.ConfigShow(e.ctx, q)
		if err != nil || cur.Key != hist[2].Key || strings.Contains(cur.Content, "topsecret") || !strings.Contains(cur.Content, "password = ***") {
			t.Fatalf("current: %+v %v", cur, err)
		}
		sq = q
		sq.At = "20261210T030700Z" // between the 2nd and 3rd change: the 2nd is in effect
		if s, err := e.op.ConfigShow(e.ctx, sq); err != nil || s.Key != hist[1].Key {
			t.Fatalf("at: %+v %v", s, err)
		}
		sq.At = "20261201T000000Z"
		if _, err := e.op.ConfigShow(e.ctx, sq); !isStatus(err, http.StatusNotFound) {
			t.Fatalf("before the history: %v", err)
		}

		dq := q
		dq.From = "20261210T030000Z"
		d, err := e.op.ConfigDiff(e.ctx, dq)
		if err != nil || d.From.Key != first.Key || d.To.Key != hist[2].Key || len(d.Options) != 1 ||
			d.Options[0] != (api.ConfigOption{Key: "[mysqld] max_connections", Old: "151", New: "500", Kind: "changed"}) {
			t.Fatalf("%+v %v", d, err)
		}
		dq.To, dq.Unified = "20261210T030500Z", true
		d, err = e.op.ConfigDiff(e.ctx, dq)
		if err != nil || !strings.Contains(d.Unified, "-max_connections = 151\n+max_connections = 500\n+slow_query_log = ON\n") {
			t.Fatalf("%+v %v", d, err)
		}
	})

	t.Run("the copy a backup was taken with", func(t *testing.T) {
		hist, _ := e.op.ConfigHistory(e.ctx, q)
		put := func(id string, started time.Time, key string) {
			t.Helper()
			b := api.Backup{ID: id, Status: api.BackupOK, Manifest: api.Manifest{BackupID: id, Env: api.EnvDev, Hostname: "db-c",
				Engine: api.EngineMySQL, StartedAt: started, FinishedAt: started.Add(time.Minute),
				Prefix: "backups/dev/db-c/mysql/full/" + id + "/", ConfigKey: key}}
			if err := ag.PutBackup(e.ctx, b); err != nil {
				t.Fatal(err)
			}
		}
		put("20261210T030600Z-aaaaaa", now, hist[1].Key)
		put("20261210T030100Z-bbbbbb", time.Date(2026, 12, 10, 3, 1, 0, 0, time.UTC), "") // recorded before M6
		for id, want := range map[string]string{"20261210T030600Z-aaaaaa": hist[1].Key, "20261210T030100Z-bbbbbb": hist[0].Key} {
			sq := q
			sq.Backup = id
			if s, err := e.op.ConfigShow(e.ctx, sq); err != nil || s.Key != want {
				t.Fatalf("%s: %+v %v", id, s, err)
			}
		}
	})

	t.Run("retention keeps keep_days and the newest keep_min copies", func(t *testing.T) {
		pol := api.DefaultConfPolicy(api.EnvDev, "db-c")
		pol.Enabled, pol.KeepMin = true, 3
		if _, err := e.op.PutConfPolicy(e.ctx, pol); err != nil {
			t.Fatal(err)
		}
		p := "backups/dev/db-c/mysql/config/my.cnf/history/"
		old := p + "20241001T000000Z-00000000.json"
		s3.Put("dba-backups", old, []byte(`{}`), time.Now().Add(-500*24*time.Hour))
		lone := "backups/dev/db-c/mongodb/config/mongod.conf/history/20241001T000000Z-11111111.json"
		s3.Put("dba-backups", lone, []byte(`{}`), time.Now().Add(-500*24*time.Hour))
		st, err := e.srv.RetentionPass(e.ctx)
		if err != nil || st.ConfigObjects != 1 {
			t.Fatalf("%+v %v", st, err)
		}
		if _, ok := s3.Get("dba-backups", old); ok {
			t.Fatal("a copy older than 400 days is kept")
		}
		if _, ok := s3.Get("dba-backups", lone); !ok {
			t.Fatal("the only copy of a file must stay")
		}
		if n := len(s3.Keys("dba-backups", p)); n != 3 {
			t.Fatalf("%d copies left", n)
		}
	})
}

func (r *recorder) all() []notify.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]notify.Event(nil), r.events...)
}
