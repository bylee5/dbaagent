package configwatch

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

const prefix = "backups/stg/db1/mysql/config/my.cnf/"

type fixture struct {
	s3      *s3test.Server
	w       *Watcher
	path    string
	now     time.Time
	reports []api.ConfigChange
	checked map[string]time.Time
	changed map[string]time.Time
	managed bool
}

func setup(t *testing.T) *fixture {
	dir := t.TempDir()
	f := &fixture{s3: s3test.New(t), path: filepath.Join(dir, "my.cnf"), managed: true,
		now: time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC), checked: map[string]time.Time{}, changed: map[string]time.Time{}}
	st := f.s3.Store(t, "b")
	f.w = f.watcher(st, filepath.Join(dir, "config-watch.json"))
	return f
}

// watcher is a new agent process on the same state file.
func (f *fixture) watcher(st *s3store.Store, state string) *Watcher {
	return &Watcher{
		Files:     []File{{Engine: "mysql", Path: f.path, Managed: func() bool { return f.managed }}},
		Bucket:    func(context.Context) (*s3store.Store, error) { return st, nil },
		Env:       api.EnvStg,
		Host:      "db1",
		StateFile: state,
		Report:    func(c api.ConfigChange) { f.reports = append(f.reports, c) },
		Checked:   func(e string, at time.Time) { f.checked[e] = at },
		Changed:   func(e string, at time.Time) { f.changed[e] = at },
		Now:       func() time.Time { return f.now },
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func (f *fixture) write(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(f.path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) check(t *testing.T) Ref {
	t.Helper()
	r, err := f.w.Check(context.Background(), "mysql")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) snapshot(t *testing.T, key string) api.ConfigSnapshot {
	t.Helper()
	raw, ok := f.s3.Get("b", key)
	if !ok {
		t.Fatalf("%s is not in the bucket", key)
	}
	var s api.ConfigSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWatch(t *testing.T) {
	f := setup(t)

	// not managed: nothing is read or written
	f.managed = false
	f.write(t, "[mysqld]\nport=3306\n")
	if r := f.check(t); r.Key != "" || len(f.s3.Keys("b", "")) != 0 {
		t.Fatalf("an unmanaged engine is not watched: %+v", r)
	}
	f.managed = true

	// first sight: initial, history and current, secrets masked
	f.write(t, "[mysqld]\nport=3306\n[client]\npassword=hunter2\n")
	r := f.check(t)
	k1 := prefix + "history/20261210T030000Z-" + r.SHA256[:8] + ".json"
	if r.Key != k1 || len(f.reports) != 1 || f.reports[0].Change != api.ConfigInitial || f.reports[0].OldKey != "" || f.reports[0].NewKey != k1 {
		t.Fatalf("%+v %+v", r, f.reports)
	}
	s := f.snapshot(t, k1)
	if strings.Contains(s.Content, "hunter2") || !strings.Contains(s.Content, "password= ***") || len(s.Mode) != 4 || s.Change != api.ConfigInitial || s.Key != k1 {
		t.Fatalf("%+v", s)
	}
	if cur := f.snapshot(t, prefix+"current.json"); cur.SHA256 != r.SHA256 {
		t.Fatalf("current: %+v", cur)
	}
	if !f.checked["mysql"].Equal(f.now) || !f.changed["mysql"].Equal(f.now) {
		t.Fatalf("metrics: %v %v", f.checked, f.changed)
	}

	// only the password changed: no change
	f.now = f.now.Add(5 * time.Minute)
	f.write(t, "[mysqld]\nport=3306\n[client]\npassword=other\n")
	if r2 := f.check(t); r2 != r || len(f.reports) != 1 || len(f.s3.Keys("b", prefix+"history/")) != 1 {
		t.Fatalf("a secret alone is not a change: %+v %d", r2, len(f.reports))
	}
	if !f.checked["mysql"].Equal(f.now) {
		t.Fatal("the check time moves on")
	}

	// a job holds the instance: the change is the job's, found when it releases
	release := f.w.Hold(context.Background(), "mysql", "j-1")
	f.write(t, "[mysqld]\nport=3307\n[client]\npassword=other\n")
	f.now = f.now.Add(time.Minute)
	release()
	if len(f.reports) != 2 || f.reports[1].Change != api.ConfigModified || f.reports[1].JobID != "j-1" || f.reports[1].OldKey != k1 {
		t.Fatalf("%+v", f.reports)
	}
	k2 := f.reports[1].NewKey

	// by hand: no job
	f.now = f.now.Add(5 * time.Minute)
	f.write(t, "[mysqld]\nport=3308\n")
	f.check(t)
	if len(f.reports) != 3 || f.reports[2].JobID != "" || f.reports[2].OldKey != k2 {
		t.Fatalf("%+v", f.reports[2])
	}

	// a restarted agent does not upload the same copy again
	f.w = f.watcher(f.s3.Store(t, "b"), f.w.StateFile)
	f.now = f.now.Add(5 * time.Minute)
	f.check(t)
	if len(f.reports) != 3 {
		t.Fatalf("restart: %+v", f.reports[3:])
	}

	// a day later current.json is rewritten with the check time, nothing reported
	before := f.snapshot(t, prefix+"current.json")
	f.now = f.now.Add(24 * time.Hour)
	f.check(t)
	after := f.snapshot(t, prefix+"current.json")
	if len(f.reports) != 3 || !after.CheckedAt.Equal(f.now) || after.Key != before.Key || after.DetectedAt != before.DetectedAt {
		t.Fatalf("daily: %+v", after)
	}

	// deleted, then created again
	os.Remove(f.path)
	f.now = f.now.Add(5 * time.Minute)
	if r := f.check(t); r.Key == "" || !strings.HasSuffix(r.Key, "-deleted.json") {
		t.Fatalf("deleted: %+v", r)
	}
	f.now = f.now.Add(5 * time.Minute)
	f.check(t) // still gone: nothing new
	f.write(t, "[mysqld]\nport=3308\n")
	f.now = f.now.Add(5 * time.Minute)
	f.check(t)
	var kinds []string
	for _, c := range f.reports {
		kinds = append(kinds, c.Change)
	}
	if strings.Join(kinds, ",") != "initial,modified,modified,deleted,created" {
		t.Fatal(kinds)
	}
	if n := len(f.s3.Keys("b", prefix+"history/")); n != 5 {
		t.Fatalf("%d history copies", n)
	}
}

func TestHistoryCopyLost(t *testing.T) {
	f := setup(t)
	f.write(t, "[mysqld]\nport=3306\n")
	r := f.check(t)
	// someone removed the copy: the daily rewrite starts the history again
	st := f.s3.Store(t, "b")
	if err := st.Delete(context.Background(), []string{r.Key}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(25 * time.Hour)
	r2 := f.check(t)
	if r2.Key == r.Key || len(f.reports) != 2 || f.reports[1].Change != api.ConfigInitial {
		t.Fatalf("%+v %+v", r2, f.reports)
	}
}

func TestSnapshot(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.write(t, "[mysqld]\nport=3306\npassword=s3cret\n")

	// an automatic copy, then a manual one in the same second with the same content: two objects
	auto := f.check(t)
	man, ok, err := f.w.Snapshot(ctx, "mysql", api.ConfManual, "cb-1")
	if err != nil || !ok || man.Key == auto.Key || man.SHA256 != auto.SHA256 {
		t.Fatalf("manual %+v %v %v (auto %+v)", man, ok, err, auto)
	}
	s := f.snapshot(t, man.Key)
	if s.Kind != api.ConfManual || s.SetID != "cb-1" || s.Change != api.ConfigCopied || strings.Contains(s.Content, "s3cret") {
		t.Fatalf("manual copy %+v", s)
	}
	last := f.reports[len(f.reports)-1]
	if last.Kind != api.ConfManual || last.SetID != "cb-1" || last.NewKey != man.Key || last.OldKey != "" {
		t.Fatalf("report %+v", last)
	}
	// the automatic history is untouched: current.json still names the automatic copy
	if cur := f.snapshot(t, prefix+"current.json"); cur.Key != auto.Key {
		t.Fatalf("current %s", cur.Key)
	}
	n := len(f.reports)
	if f.check(t); len(f.reports) != n {
		t.Fatal("a manual copy made the next check report a change")
	}

	// backup copies are reused while the content stays
	b1, _, _ := f.w.Snapshot(ctx, "mysql", api.ConfBackup, "")
	f.now = f.now.Add(time.Hour)
	b2, _, _ := f.w.Snapshot(ctx, "mysql", api.ConfBackup, "")
	if b1.Key == "" || b1 != b2 || f.snapshot(t, b1.Key).Kind != api.ConfBackup {
		t.Fatalf("backup copies %+v %+v", b1, b2)
	}
	f.write(t, "[mysqld]\nport=3307\n")
	if b3, _, _ := f.w.Snapshot(ctx, "mysql", api.ConfBackup, ""); b3.Key == b1.Key {
		t.Fatal("changed content reused the old backup copy")
	}

	// not managed or no file: nothing
	f.managed = false
	if _, ok, err := f.w.Snapshot(ctx, "mysql", api.ConfManual, "cb-2"); ok || err != nil {
		t.Fatalf("unmanaged: %v %v", ok, err)
	}
	if got := f.w.Watched(context.Background()); len(got) != 0 {
		t.Fatalf("watched %v", got)
	}
}

func TestPolicyOff(t *testing.T) {
	f := setup(t)
	f.write(t, "[mysqld]\nport=3306\n")
	pol := api.DefaultConfPolicy(api.EnvStg, "db1") // off
	f.w.Policy = func() api.ConfPolicy { return pol }
	off := make(chan string, 10)
	f.w.Off = func(e string) {
		select {
		case off <- e:
		default:
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.w.Run(ctx); close(done) }()
	var got string
	select {
	case got = <-off:
	case <-time.After(5 * time.Second):
	}
	cancel()
	<-done
	if got != "mysql" || len(f.reports) != 0 {
		t.Fatalf("off %q reports %v", got, f.reports)
	}
	// a job's end checks nothing while the policy is off
	f.w.Hold(context.Background(), "mysql", "j-1")()
	if len(f.reports) != 0 {
		t.Fatalf("hold reported %v", f.reports)
	}
	pol.Enabled, pol.IntervalMin = true, 7
	if !f.w.Enabled() || f.w.every() != 7*time.Minute {
		t.Fatalf("on: %v %v", f.w.Enabled(), f.w.every())
	}
}

// TestVirtualFile: a file made by Read (SQL Server's settings) is kept like a file, a change
// of its text is a new copy, and it reads as missing while the engine cannot give it.
func TestVirtualFile(t *testing.T) {
	f := setup(t)
	text, rerr := "[server]\nmax degree of parallelism = 0\n", error(nil)
	f.w.Files = []File{{Engine: "mssql", Path: "mssql-config.txt", Read: func(context.Context) ([]byte, error) { return []byte(text), rerr }}}
	r, err := f.w.Check(context.Background(), "mssql")
	if err != nil || r.Key == "" {
		t.Fatalf("%+v %v", r, err)
	}
	s := f.snapshot(t, r.Key)
	if s.Content != text || s.Mode != "virtual" || s.Path != "mssql-config.txt" {
		t.Fatalf("%+v", s)
	}
	f.now = f.now.Add(time.Minute)
	text = "[server]\nmax degree of parallelism = 4\n"
	r2, err := f.w.Check(context.Background(), "mssql")
	if err != nil || r2.Key == r.Key || len(f.reports) != 2 || f.reports[1].Change != api.ConfigModified {
		t.Fatalf("%+v %v %+v", r2, err, f.reports)
	}
	if c := f.w.Candidates(context.Background()); len(c) != 1 || c[0].Missing || c[0].Format != "ini" {
		t.Fatalf("candidates %+v", c)
	}
	rerr = fs.ErrNotExist // not adopted (any more): no copy, no error
	if _, err := f.w.Check(context.Background(), "mssql"); err != nil {
		t.Fatal(err)
	}
}
