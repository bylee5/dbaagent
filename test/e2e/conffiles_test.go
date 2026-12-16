package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestConfFiles drives conf backup step 2 (docs/conf-backup-redesign.md 14) through a real
// controller: the conf files of packages other than the engines (an exporter's env file, a text
// extra path) reported the way an agent does, their option and line diffs, the file list,
// Slack batching, the policy's package and path lists, and retention keeping a DB backup's conf
// set. The agent side (catalog, globs, masking) is covered by internal/agent/configwatch.
func TestConfFiles(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	bucket := s3.Store(t, "dba-backups")
	e.srv.SetBucket(bucket)
	ag := e.enrolledClient(t, "db-f")
	if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-f"}, Policy: api.ConfPolicy{Enabled: true}, Fields: []string{"enabled"}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour) // retention reads the time in the keys
	const envFile, textFile = "/etc/mysqld-exporter/mysqld-exporter.env", "/etc/logrotate.d/mysql"
	// put writes a copy where the agent would and reports it
	put := func(pkg, path, format, content, change, old string, at time.Time) string {
		t.Helper()
		prefix := configfile.FilePrefix("dev", "db-f", pkg, path, "")
		snap := api.ConfigSnapshot{Path: path, Package: pkg, Format: format, Content: content, SHA256: configfile.SHA256(content),
			DetectedAt: at, CheckedAt: at, Change: change}
		snap.Key = configfile.HistoryKey(prefix, at, snap.SHA256)
		raw, _ := json.Marshal(snap)
		if err := bucket.Put(e.ctx, snap.Key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		_ = bucket.Put(e.ctx, configfile.CurrentKey(prefix), bytes.NewReader(raw))
		if err := ag.PostConfigChange(e.ctx, api.ConfigChange{Path: path, Package: pkg, Format: format, Change: change, OldKey: old,
			NewKey: snap.Key, SHA256: snap.SHA256, DetectedAt: at}); err != nil {
			t.Fatal(err)
		}
		return snap.Key
	}

	var envKeys []string
	t.Run("an exporter's env file: options, masked", func(t *testing.T) {
		envKeys = append(envKeys, put("mysqld-exporter", envFile, catalog.FormatEnv,
			configfile.RedactAs(catalog.FormatEnv, catalog.DefaultSecrets, "DATA_SOURCE_PASSWORD=pw\nOPTS=--collect.a\n"), api.ConfigInitial, "", t0))
		envKeys = append(envKeys, put("mysqld-exporter", envFile, catalog.FormatEnv,
			configfile.RedactAs(catalog.FormatEnv, catalog.DefaultSecrets, "DATA_SOURCE_PASSWORD=pw2\nOPTS=--collect.b\n"), api.ConfigModified, envKeys[0], t0.Add(time.Minute)))
		ev := e.alerts.wait(t, envFile)
		if !strings.Contains(ev.Text, "db-f: "+envFile+" modified by hand") || !strings.Contains(ev.Text, "1 option: ~ OPTS=--collect.a→--collect.b") ||
			strings.Contains(ev.Text, "pw2") {
			t.Fatalf("%+v", ev)
		}
		q := opclient.ConfigQuery{Host: "db-f", Path: envFile}
		hist, err := e.op.ConfigHistory(e.ctx, q)
		if err != nil || len(hist) != 2 || hist[1].Package != "mysqld-exporter" || hist[1].Path != envFile {
			t.Fatalf("history %+v %v", hist, err)
		}
		q.From = hist[0].DetectedAt.Format(configfile.TimeFormat)
		d, err := e.op.ConfigDiff(e.ctx, q)
		if err != nil || len(d.Options) != 1 || d.Options[0].Key != "OPTS" || d.Lines != "" {
			t.Fatalf("diff %+v %v", d, err)
		}
	})

	t.Run("a text extra path: lines only", func(t *testing.T) {
		k0 := put(catalog.ExtraPackage, textFile, catalog.FormatText, "/data/mysql/logs/*.log {\n daily\n}\n", api.ConfigInitial, "", t0)
		put(catalog.ExtraPackage, textFile, catalog.FormatText, "/data/mysql/logs/*.log {\n weekly\n rotate 4\n}\n", api.ConfigModified, k0, t0.Add(2*time.Minute))
		ev := e.alerts.wait(t, textFile)
		if !strings.Contains(ev.Text, "2 line(s) added, 1 removed (text file: no options)") {
			t.Fatalf("%+v", ev)
		}
		d, err := e.op.ConfigDiff(e.ctx, opclient.ConfigQuery{Host: "db-f", Path: textFile, From: t0.Format(configfile.TimeFormat), Unified: true})
		if err != nil || len(d.Options) != 0 || !strings.Contains(d.Unified, "+ rotate 4") || d.Lines == "" {
			t.Fatalf("diff %+v %v", d, err)
		}
	})

	t.Run("refused reports", func(t *testing.T) {
		for _, ch := range []api.ConfigChange{
			{Path: "/etc/dba-agent/secrets/mysql.cnf", Package: catalog.ExtraPackage, Change: api.ConfigInitial},
			{Path: "/etc/x.conf", Package: "no-such-package", Change: api.ConfigInitial},
		} {
			ch.NewKey = configfile.HistoryKey(configfile.FilePrefix("dev", "db-f", ch.Package, ch.Path, ""), t0, "0123456789")
			if err := ag.PostConfigChange(e.ctx, ch); err == nil || !strings.Contains(err.Error(), "400") {
				t.Fatalf("%s: %v", ch.Path, err)
			}
		}
	})

	t.Run("the file list", func(t *testing.T) {
		fs, err := e.op.ListConfFiles(e.ctx, "db-f")
		if err != nil || len(fs) != 3 {
			t.Fatalf("%+v %v", fs, err)
		}
		// the engine first (never copied: listed from the inventory), then catalog order, extra last
		if fs[0].Engine != api.EngineMySQL || fs[0].Path != "" || fs[1].Path != envFile || fs[1].Copies != 2 || fs[2].Package != catalog.ExtraPackage {
			t.Fatalf("%+v", fs)
		}
	})

	t.Run("changes by hand within a minute are one message", func(t *testing.T) {
		e.srv.SetConfNotifyWindow(300 * time.Millisecond)
		defer e.srv.SetConfNotifyWindow(0)
		before := len(e.alerts.all())
		k := put("mysqld-exporter", envFile, catalog.FormatEnv, "OPTS=--collect.c\n", api.ConfigModified, envKeys[1], t0.Add(3*time.Minute))
		envKeys = append(envKeys, k)
		put(catalog.ExtraPackage, textFile, catalog.FormatText, "x\n", api.ConfigModified, "", t0.Add(3*time.Minute))
		ev := e.alerts.wait(t, "2 conf files changed by hand")
		if !strings.Contains(ev.Text, envFile) || !strings.Contains(ev.Text, textFile) || len(e.alerts.all()) != before+1 {
			t.Fatalf("%+v (%d alerts before, %d now)", ev, before, len(e.alerts.all()))
		}
	})

	t.Run("policy lists", func(t *testing.T) {
		ok := api.ConfPolicyApply{Hosts: []string{"db-f"}, Fields: []string{"off", "extra_paths", "extra_keys"},
			Policy: api.ConfPolicy{Off: []string{"datadog-agent"}, ExtraPaths: []string{"/etc/my.cnf.d/*.cnf"}, ExtraKeys: []string{"dsn"}}}
		got, err := e.op.ApplyConfPolicy(e.ctx, ok)
		if err != nil || len(got[0].Off) != 1 || got[0].ExtraPaths[0] != "/etc/my.cnf.d/*.cnf" || !got[0].Enabled {
			t.Fatalf("%+v %v", got, err)
		}
		if p, _ := ag.ConfPolicy(e.ctx); len(p.ExtraKeys) != 1 || p.ExtraKeys[0] != "dsn" {
			t.Fatalf("agent view %+v", p)
		}
		for _, bad := range []api.ConfPolicy{{ExtraPaths: []string{"/home/a/.my.cnf"}}, {ExtraPaths: []string{"/etc/mongodb/keyfile"}}, {Off: []string{"nginx"}}} {
			req := api.ConfPolicyApply{Hosts: []string{"db-f"}, Fields: []string{"off", "extra_paths"}, Policy: bad}
			if _, err := e.op.ApplyConfPolicy(e.ctx, req); status(err) != http.StatusBadRequest {
				t.Fatalf("%+v: %v", bad, err)
			}
		}
	})

	t.Run("web: files of the server", func(t *testing.T) {
		base := e.startWeb(t)
		w := e.newWebClient(t, base)
		u, _ := url.Parse(base)
		w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "tester"), Path: "/"}})
		w.get("/config?host=db-f&path=" + url.QueryEscape(envFile))
		w.expect(200, "/config", "mysqld-exporter · "+envFile)
		if !strings.Contains(w.body, `class="file-list"`) || !strings.Contains(w.body, "logrotate.d") {
			t.Fatalf("%.3000s", w.body)
		}
		w.get("/config?host=db-f&path=" + url.QueryEscape(textFile))
		w.expect(200, "/config", "text 파일은 옵션 비교 없이")
	})
	t.Run("retention keeps a DB backup's conf set", func(t *testing.T) {
		a, err := e.store.GetAgentByHostname(e.ctx, "db-f")
		if err != nil {
			t.Fatal(err)
		}
		// keep 1 day, at least 1 copy of each file: of the exporter's three copies the newest stays
		// and so does the one a backup names; of the text file's three the newest
		if _, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-f"}, Fields: []string{"keep_days", "keep_min"},
			Policy: api.ConfPolicy{KeepDays: 1, KeepMin: 1}}); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := e.store.PutBackup(e.ctx, api.Backup{ID: "b-cf", AgentID: a.ID, Status: api.BackupOK, RecordedAt: now,
			Manifest: api.Manifest{BackupID: "b-cf", Env: api.EnvDev, Hostname: "db-f", Engine: api.EngineMySQL, StartedAt: now, FinishedAt: now,
				ConfSet: []api.ConfRef{{Package: "mysqld-exporter", Path: envFile, Key: envKeys[1]}}}}); err != nil {
			t.Fatal(err)
		}
		st, err := e.srv.RetentionPass(e.ctx)
		if err != nil || st.ConfigObjects != 3 {
			t.Fatalf("%+v %v", st, err)
		}
		if _, ok := s3.Get("dba-backups", envKeys[0]); ok {
			t.Fatal("an old copy no backup names is kept")
		}
		if _, ok := s3.Get("dba-backups", envKeys[1]); !ok {
			t.Fatal("retention removed the copy a live backup's conf set names")
		}
		show, err := e.op.ConfigShow(e.ctx, opclient.ConfigQuery{Host: "db-f", Path: envFile, Backup: "b-cf"})
		if err != nil || show.Key != envKeys[1] {
			t.Fatalf("show --backup %+v %v", show, err)
		}
	})

	t.Run("per-file rules", func(t *testing.T) {
		const agentYAML = "/etc/dba-agent/agent.yaml"
		if err := ag.PutInventory(e.ctx, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL, Managed: true}},
			ConfFiles: []api.ConfTarget{{Package: "mysqld-exporter", Path: envFile, Format: catalog.FormatEnv},
				{Package: "dba-agent", Path: agentYAML, Format: catalog.FormatYAML},
				{Package: catalog.ExtraPackage, Path: textFile, Format: catalog.FormatText}}}); err != nil {
			t.Fatal(err)
		}
		rules := []api.ConfFileRule{{Path: envFile, Notify: api.ConfNotifyOff, KeepDays: 3650, KeepMin: 50}, {Path: textFile, Off: true},
			{Path: "/etc/nothing"}} // a rule that changes nothing is dropped
		got, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-f"}, Fields: []string{"files"}, Policy: api.ConfPolicy{Files: rules}})
		if err != nil || len(got[0].Files) != 2 || got[0].Files[1].Path != envFile || !got[0].Enabled {
			t.Fatalf("%+v %v", got, err)
		}
		if p, _ := ag.ConfPolicy(e.ctx); !p.FileOff(textFile) || p.FileOff(envFile) {
			t.Fatalf("agent view %+v", p)
		}
		for _, bad := range [][]api.ConfFileRule{{{Path: "relative", Off: true}}, {{Path: envFile, Notify: "loud"}}, {{Path: envFile, KeepDays: 9999}}} {
			req := api.ConfPolicyApply{Hosts: []string{"db-f"}, Fields: []string{"files"}, Policy: api.ConfPolicy{Files: bad}}
			if _, err := e.op.ApplyConfPolicy(e.ctx, req); status(err) != http.StatusBadRequest {
				t.Fatalf("%+v: %v", bad, err)
			}
		}

		// the list: the agent's files, those without copies too, with their rules
		fs, err := e.op.ListConfFiles(e.ctx, "db-f")
		if err != nil {
			t.Fatal(err)
		}
		byPath := map[string]api.ConfFile{}
		for _, f := range fs {
			byPath[f.Path] = f
		}
		if f := byPath[agentYAML]; !f.Reported || f.Copies != 0 || f.Format != catalog.FormatYAML || !f.Rule.Empty() {
			t.Fatalf("agent.yaml %+v", f)
		}
		if f := byPath[envFile]; f.Rule.Notify != api.ConfNotifyOff || f.Rule.KeepMin != 50 || f.Copies == 0 {
			t.Fatalf("env %+v", f)
		}
		if !byPath[textFile].Rule.Off {
			t.Fatalf("text %+v", byPath[textFile])
		}

		// the file's notify level: off for the env file, the server's for agent.yaml
		before := len(e.alerts.all())
		k := put("mysqld-exporter", envFile, catalog.FormatEnv, "OPTS=--collect.d\n", api.ConfigModified, envKeys[len(envKeys)-1], t0.Add(5*time.Minute))
		envKeys = append(envKeys, k)
		put("dba-agent", agentYAML, catalog.FormatYAML, "log_level: debug\n", api.ConfigModified, "", t0.Add(5*time.Minute))
		e.alerts.wait(t, agentYAML)
		for _, ev := range e.alerts.all()[before:] {
			if strings.Contains(ev.Text, envFile) {
				t.Fatalf("the env file's notify is off: %+v", ev)
			}
		}

		// the file's retention: 3650 days, at least 50, so its old copies stay
		envKeys = append(envKeys, put("mysqld-exporter", envFile, catalog.FormatEnv, "OPTS=--collect.e\n", api.ConfigModified, k, t0.Add(6*time.Minute)))
		st, err := e.srv.RetentionPass(e.ctx)
		if err != nil || st.ConfigObjects != 0 {
			t.Fatalf("%+v %v", st, err)
		}
		for _, k := range envKeys[1:] {
			if _, ok := s3.Get("dba-backups", k); !ok {
				t.Fatalf("%s: the file's own retention keeps it", k)
			}
		}
		// back to the server's: 1 day, at least 1
		if _, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-f"}, Fields: []string{"files"},
			Policy: api.ConfPolicy{Files: []api.ConfFileRule{{Path: textFile, Off: true}}}}); err != nil {
			t.Fatal(err)
		}
		if st, err := e.srv.RetentionPass(e.ctx); err != nil || st.ConfigObjects != 2 {
			t.Fatalf("server's retention %+v %v", st, err)
		}

		// web: the server's per-file page
		base := e.startWeb(t)
		w := e.newWebClient(t, base)
		u, _ := url.Parse(base)
		w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "tester"), Path: "/"}})
		w.get("/policies?tab=file&edit=db-f")
		w.expect(200, "/policies", "파일별 정책")
		if !strings.Contains(w.body, agentYAML) || !strings.Contains(w.body, `data-path="`+textFile+`" data-was="off"`) {
			t.Fatalf("%.4000s", w.body)
		}
		w.get("/policies?tab=file")
		w.expect(200, "/policies", "뺀 파일 1개")
		w.get("/policies?tab=file&edit=nope")
		w.expect(200, "/policies", "nope")
		w.get("/config?tab=policy&edit=db-f") // shared before the move
		w.expect(200, "/policies?edit=db-f&tab=file", "파일별 정책")
	})
}
