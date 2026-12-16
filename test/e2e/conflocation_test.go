package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// TestConfLocation drives file backup step 3 (docs/conf-backup-redesign.md 8, 9) through a real
// controller: the policy's location (s3, local, both; a named storage), copies kept locally or in
// a named storage read back, local retention by a conf_delete job, and deleting a manual file
// backup whose copies are local. The agent side is covered by internal/agent/configwatch.
func TestConfLocation(t *testing.T) {
	e := startController(t)
	s3 := s3test.New(t)
	e.srv.SetBucket(s3.Store(t, "dba-backups"))
	archive := api.Storage{Name: "archive", Bucket: "dba-archive", Region: "us-east-1", Prefix: "dba/"}
	archiveStore := s3.Store(t, "dba-archive")
	e.srv.SetStorageStore(archive, archiveStore)
	ag := e.enrolledClient(t, "db-l")
	const path = "/etc/node-exporter/node-exporter.env"
	apply := func(p api.ConfPolicy, fields ...string) error {
		_, err := e.op.ApplyConfPolicy(e.ctx, api.ConfPolicyApply{Hosts: []string{"db-l"}, Policy: p, Fields: fields})
		return err
	}

	t.Run("the policy's location", func(t *testing.T) {
		if err := apply(api.ConfPolicy{Location: "nas"}, "location"); status(err) != http.StatusBadRequest {
			t.Fatalf("nas: %v", err)
		}
		if err := apply(api.ConfPolicy{Location: api.LocationBoth, Storage: "archive"}, "location", "storage"); status(err) != http.StatusBadRequest {
			t.Fatalf("a storage that does not exist: %v", err)
		}
		if _, err := e.op.PutStorage(e.ctx, archive); err != nil {
			t.Fatal(err)
		}
		if err := apply(api.ConfPolicy{Location: api.LocationLocal, Storage: "archive"}, "location", "storage"); status(err) != http.StatusBadRequest {
			t.Fatalf("local has no storage: %v", err)
		}
		if err := apply(api.ConfPolicy{Enabled: true, Location: api.LocationBoth, Storage: "archive", LocalPath: "/data/conf/", LocalKeep: 2},
			"enabled", "location", "storage", "local_path", "local_keep"); err != nil {
			t.Fatal(err)
		}
		p, err := ag.ConfPolicy(e.ctx)
		if err != nil || p.Location != api.LocationBoth || p.LocalPath != "/data/conf" || p.LocalKeep != 2 || p.Resolved == nil ||
			p.Resolved.Bucket != "dba-archive" {
			t.Fatalf("agent view %+v %v", p, err)
		}
		if err := apply(api.ConfPolicy{Location: api.LocationLocal}, "location", "storage"); err != nil {
			t.Fatal(err)
		}
		if p, _ := ag.ConfPolicy(e.ctx); p.Location != api.LocationLocal || p.Storage != "" || p.Resolved != nil || p.LocalPath != "/data/conf" {
			t.Fatalf("local %+v", p)
		}
	})

	t0 := time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)
	prefix := configfile.FilePrefix("dev", "db-l", "node-exporter", path, "")
	// report a copy the way the agent does: local ones come with the copy itself
	report := func(content, change, kind, set, location, old string, at time.Time) string {
		t.Helper()
		snap := api.ConfigSnapshot{Path: path, Package: "node-exporter", Format: catalog.FormatEnv, Content: content,
			SHA256: configfile.SHA256(content), DetectedAt: at, CheckedAt: at, Change: change, Kind: kind, SetID: set}
		snap.Key = configfile.HistoryKey(prefix, at, snap.SHA256)
		ch := api.ConfigChange{Path: path, Package: "node-exporter", Format: catalog.FormatEnv, Change: change, OldKey: old,
			NewKey: snap.Key, SHA256: snap.SHA256, DetectedAt: at, Kind: kind, SetID: set, Location: location}
		if location != api.LocationS3 {
			ch.LocalPath = "/data/conf"
		}
		switch location {
		case api.LocationLocal:
			ch.Copy = &snap
		case api.LocationBoth:
			ch.Storage = "archive"
			raw, _ := json.Marshal(snap)
			if err := archiveStore.Put(e.ctx, snap.Key, bytes.NewReader(raw)); err != nil {
				t.Fatal(err)
			}
		}
		if err := ag.PostConfigChange(e.ctx, ch); err != nil {
			t.Fatal(err)
		}
		return snap.Key
	}
	var keys []string
	q := opclient.ConfigQuery{Host: "db-l", Path: path}

	t.Run("local copies are read from the controller's record", func(t *testing.T) {
		// a local copy without the copy itself is refused
		if err := ag.PostConfigChange(e.ctx, api.ConfigChange{Path: path, Package: "node-exporter", Change: api.ConfigInitial,
			NewKey: configfile.HistoryKey(prefix, t0, "abcdef12"), DetectedAt: t0, Location: api.LocationLocal, LocalPath: "/data/conf"}); err == nil || !strings.Contains(err.Error(), "comes with the copy") {
			t.Fatalf("no copy: %v", err)
		}
		for i, v := range []string{"A=1\n", "A=2\n", "A=3\n", "A=4\n"} {
			change, old := api.ConfigModified, ""
			if i == 0 {
				change = api.ConfigInitial
			} else {
				old = keys[i-1]
			}
			keys = append(keys, report(v, change, "", "", api.LocationLocal, old, t0.Add(time.Duration(i)*time.Hour)))
		}
		hist, err := e.op.ConfigHistory(e.ctx, q)
		if err != nil || len(hist) != 4 || hist[3].Key != keys[3] || hist[3].Location != "local:/data/conf" {
			t.Fatalf("history %+v %v", hist, err)
		}
		snap, err := e.op.ConfigShow(e.ctx, q)
		if err != nil || snap.Content != "A=4\n" || snap.Key != keys[3] {
			t.Fatalf("show %+v %v", snap, err)
		}
		q.From = hist[0].DetectedAt.Format(configfile.TimeFormat)
		d, err := e.op.ConfigDiff(e.ctx, q)
		if err != nil || len(d.Options) != 1 || d.Options[0].Old != "1" || d.Options[0].New != "4" {
			t.Fatalf("diff %+v %v", d, err)
		}
		q.From = ""
	})

	t.Run("a copy at both is read from its named storage", func(t *testing.T) {
		k := report("A=5\n", api.ConfigModified, "", "", api.LocationBoth, keys[3], t0.Add(4*time.Hour))
		keys = append(keys, k)
		snap, err := e.op.ConfigShow(e.ctx, q)
		if err != nil || snap.Content != "A=5\n" || snap.Key != k {
			t.Fatalf("show %+v %v", snap, err)
		}
		hist, _ := e.op.ConfigHistory(e.ctx, q)
		if hist[len(hist)-1].Location != "local:/data/conf + s3:archive" {
			t.Fatalf("history %+v", hist[len(hist)-1])
		}
	})

	t.Run("local retention: the copies past local_keep go by a conf_delete job", func(t *testing.T) {
		if _, err := e.srv.RetentionPass(e.ctx); err != nil {
			t.Fatal(err)
		}
		j, err := ag.NextJob(e.ctx, time.Second)
		if err != nil || j == nil || j.Type != "conf_delete" {
			t.Fatalf("job %+v %v", j, err)
		}
		var p api.ConfDeleteParams
		_ = json.Unmarshal(j.Params, &p)
		// local_keep 2: the 2 newest local copies stay (keys[3], keys[4]); the both copy is new in S3
		if len(p.Copies) != 3 || p.Copies[0].Key != keys[0] || p.Copies[2].Key != keys[2] || p.Copies[0].Dir != "/data/conf" {
			t.Fatalf("params %+v", p)
		}
		// a second pass while the job waits makes no second job
		if _, err := e.srv.RetentionPass(e.ctx); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(api.ConfDeleteResult{Deleted: []string{keys[0], keys[1], keys[2], "backups/dev/db-other/x"}})
		for _, st := range []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded} {
			ev := api.JobEvent{State: st}
			if st == api.JobSucceeded {
				ev.Result = raw
			}
			if _, err := ag.Report(e.ctx, j.ID, ev); err != nil {
				t.Fatal(err)
			}
		}
		if next, _ := ag.NextJob(e.ctx, 100*time.Millisecond); next != nil {
			t.Fatalf("a second job %+v", next)
		}
		hist, err := e.op.ConfigHistory(e.ctx, q)
		if err != nil || len(hist) != 2 || hist[0].Key != keys[3] {
			t.Fatalf("history %+v %v", hist, err)
		}
	})

	t.Run("deleting a manual file backup with local copies", func(t *testing.T) {
		cs, err := e.op.CreateConfBackup(e.ctx, "db-l", "before tuning")
		if err != nil {
			t.Fatal(err)
		}
		j, _ := ag.NextJob(e.ctx, time.Second)
		if j == nil || j.Type != "conf_backup" {
			t.Fatalf("job %+v", j)
		}
		k := report("A=5\n", api.ConfigCopied, api.ConfManual, cs.ID, api.LocationLocal, "", t0.Add(5*time.Hour))
		for _, st := range []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded} {
			if _, err := ag.Report(e.ctx, j.ID, api.JobEvent{State: st}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.op.DeleteConfBackup(e.ctx, cs.ID); err != nil {
			t.Fatal(err)
		}
		del, _ := ag.NextJob(e.ctx, time.Second)
		var p api.ConfDeleteParams
		if del != nil {
			_ = json.Unmarshal(del.Params, &p)
		}
		if del == nil || del.Type != "conf_delete" || len(p.Copies) != 1 || p.Copies[0].Key != k {
			t.Fatalf("delete job %+v %+v", del, p)
		}
	})
}
