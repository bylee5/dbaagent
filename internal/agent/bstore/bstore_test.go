package bstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

func put(t *testing.T, st *s3store.Store, m api.Manifest) {
	t.Helper()
	if err := st.PutBytes(context.Background(), m.Prefix+"data/part-000000", []byte("data-"+m.BackupID)); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	if err := st.PutBytes(context.Background(), m.Prefix+"manifest.json", b); err != nil {
		t.Fatal(err)
	}
}

func manifest(id string, at time.Time, kind, level string) api.Manifest {
	return api.Manifest{BackupID: id, Env: api.EnvDev, Hostname: "h1", Engine: api.EngineMySQL,
		Prefix: Prefix(api.EnvDev, "h1", api.EngineMySQL, id), StartedAt: at, Kind: kind, Level: level, Method: api.MethodPhysical}
}

func TestFinishMirrorAndPrune(t *testing.T) {
	ctx := context.Background()
	local, _ := s3store.NewLocal(t.TempDir())
	remote, _ := s3store.NewLocal(t.TempDir())
	m := manifest("20261215T030000Z-aaaaaa", time.Now(), api.BackupAuto, api.LevelFull)
	if err := local.PutBytes(ctx, m.Prefix+"data/part-000000", []byte("x")); err != nil {
		t.Fatal(err)
	}
	primary := Target{Store: local, Copy: api.ManifestCopy{Location: api.LocationLocal, Path: local.Dir()}}
	mirror := &Target{Store: remote, Copy: api.ManifestCopy{Location: api.LocationS3, Bucket: "b"}}
	if err := Finish(ctx, &m, primary, mirror); err != nil {
		t.Fatal(err)
	}
	if m.LocationOf() != api.LocationBoth || m.Bucket != "b" {
		t.Fatalf("copies %+v bucket %q", m.Copies, m.Bucket)
	}
	if _, err := remote.Get(ctx, m.Prefix+"manifest.json"); err != nil {
		t.Fatalf("mirror has no manifest: %v", err)
	}

	// prune: keep 2 full chains; manual backups stay
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	ids := []struct {
		id, kind, level string
	}{
		{"20261201T030000Z-000001", api.BackupAuto, api.LevelFull},
		{"20261202T030000Z-000002", api.BackupAuto, api.LevelIncremental},
		{"20261203T030000Z-000003", api.BackupManual, api.LevelFull},
		{"20261204T030000Z-000004", api.BackupAuto, api.LevelFull},
		{"20261205T030000Z-000005", api.BackupAuto, api.LevelIncremental},
		{"20261206T030000Z-000006", api.BackupAuto, api.LevelFull},
	}
	st, _ := s3store.NewLocal(t.TempDir())
	for i, x := range ids {
		put(t, st, manifest(x.id, base.Add(time.Duration(i)*24*time.Hour), x.kind, x.level))
	}
	var recorded []api.Backup
	res, err := Prune(ctx, st, api.EnvDev, "h1", api.EngineMySQL, 2, 0, base.Add(30*24*time.Hour), func(b api.Backup) { recorded = append(recorded, b) })
	if err != nil || res.Deleted != 2 || res.Over {
		t.Fatalf("pruned %+v %v", res, err)
	}
	left, _ := Manifests(ctx, st, api.EnvDev, "h1", api.EngineMySQL)
	var got []string
	for _, m := range left {
		got = append(got, m.BackupID[len(m.BackupID)-1:])
	}
	if strings.Join(got, ",") != "6,5,4,3" {
		t.Fatalf("left %v", got)
	}
	if len(recorded) != 2 || recorded[0].Manifest.HasLive(api.LocationLocal) || recorded[0].Manifest.Copies[0].DeletedBy != AgentUser {
		t.Fatalf("recorded %+v", recorded)
	}
}

// TestPrunedCap: past the size cap the oldest automatic chains go, never the newest chain nor
// a manual backup; the keep rule still applies.
func TestPrunedCap(t *testing.T) {
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	ids := []struct {
		kind, level string
		gb          int64
	}{ // oldest first
		{api.BackupAuto, api.LevelIncremental, 1}, // its full backup is gone: goes with the oldest chain
		{api.BackupAuto, api.LevelFull, 10},
		{api.BackupAuto, api.LevelIncremental, 1},
		{api.BackupManual, api.LevelFull, 10},
		{api.BackupAuto, api.LevelFull, 10},
		{api.BackupAuto, api.LevelIncremental, 2},
		{api.BackupAuto, api.LevelFull, 10},
		{api.BackupAuto, api.LevelIncremental, 1},
	}
	var all []localBackup
	for i := len(ids) - 1; i >= 0; i-- { // newest first, as listLocal
		x := ids[i]
		id := fmt.Sprintf("202612%02dT030000Z-%06d", i+1, i+1)
		all = append(all, localBackup{m: manifest(id, base.Add(time.Duration(i)*24*time.Hour), x.kind, x.level), bytes: x.gb << 30})
	}
	names := func(bs []localBackup) string {
		var out []string
		for _, b := range bs {
			out = append(out, b.m.BackupID[len(b.m.BackupID)-1:])
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		keep  int
		maxGB int64
		want  string
		left  int64
		over  bool
	}{
		{10, 0, "", 45, false},           // no cap, keep all
		{10, 100, "", 45, false},         // under the cap
		{10, 40, "3,2,1", 33, false},     // the oldest chain (with the orphan incremental)
		{10, 30, "6,5,3,2,1", 21, false}, // two chains
		{10, 20, "6,5,3,2,1", 21, true},  // the newest chain and the manual backup stay: still over
		{2, 0, "3,2,1", 33, false},       // the keep rule alone
		{1, 25, "6,5,3,2,1", 21, false},  // both
	}
	for _, c := range cases {
		got, left, over := pruned(all, c.keep, c.maxGB<<30)
		if names(got) != c.want || left != c.left<<30 || over != c.over {
			t.Errorf("keep %d cap %dGB: pruned %q left %dGB over %v; want %q %dGB %v", c.keep, c.maxGB, names(got), left>>30, over, c.want, c.left, c.over)
		}
	}
}

func TestJobs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	local, _ := s3store.NewLocal(dir)
	remote, _ := s3store.NewLocal(t.TempDir())
	m := manifest("20261215T030000Z-bbbbbb", time.Now(), api.BackupManual, api.LevelFull)
	m.Copies = []api.ManifestCopy{{Location: api.LocationLocal, Path: local.Dir()}}
	put(t, local, m)
	var rec []api.Backup
	o := &Opener{Default: func(context.Context) (*s3store.Store, error) { return remote, nil }}
	jobs := Jobs{Stores: o, Env: api.EnvDev, Host: "h1", Record: func(b api.Backup) { rec = append(rec, b) }}
	prog := func(string, float64) {}

	params, _ := json.Marshal(api.BackupCopyParams{BackupID: m.BackupID, Engine: api.EngineMySQL, Path: dir})
	if _, err := (CopyJob{jobs}).Run(ctx, api.Job{Params: params}, prog); err != nil {
		t.Fatal(err)
	}
	if b, err := remote.Get(ctx, m.Prefix+"data/part-000000"); err != nil || !bytes.Equal(b, []byte("data-"+m.BackupID)) {
		t.Fatalf("copied %q %v", b, err)
	}
	if len(rec) != 1 || rec[0].Manifest.LocationOf() != api.LocationBoth {
		t.Fatalf("copy record %+v", rec)
	}

	params, _ = json.Marshal(api.BackupDeleteParams{Backups: []api.BackupRef{{ID: m.BackupID, Engine: api.EngineMySQL, Path: dir},
		{ID: "20261215T030000Z-cccccc", Engine: api.EngineMySQL, Path: dir}}, By: "alice"})
	out, err := (Delete{jobs}).Run(ctx, api.Job{Params: params}, prog)
	if err != nil {
		t.Fatal(err)
	}
	var res api.BackupDeleteResult
	_ = json.Unmarshal(out, &res)
	if len(res.Deleted) != 1 || len(res.Missing) != 1 {
		t.Fatalf("delete result %+v", res)
	}
	if _, err := local.Get(ctx, m.Prefix+"manifest.json"); err == nil {
		t.Fatal("local manifest still there")
	}
	if last := rec[len(rec)-1]; last.Manifest.HasLive(api.LocationLocal) || last.Manifest.Copies[0].DeletedBy != "alice" {
		t.Fatalf("delete record %+v", last.Manifest.Copies)
	}

	params, _ = json.Marshal(api.StorageCheckParams{Location: api.LocationLocal, LocalPath: dir})
	out, err = (Check{jobs}).Run(ctx, api.Job{Params: params}, prog)
	var cr api.StorageCheckResult
	_ = json.Unmarshal(out, &cr)
	if err != nil || !cr.Writable || !cr.Readable {
		t.Fatalf("check %+v %v", cr, err)
	}
	params, _ = json.Marshal(api.BackupDeleteParams{Backups: []api.BackupRef{{ID: m.BackupID, Engine: api.EngineMySQL, Path: "relative"}}})
	if err := (Delete{jobs}).Precheck(ctx, api.Job{Params: params}, prog); err == nil {
		t.Fatal("relative path accepted")
	}
}

func TestPartsRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, _ := s3store.NewLocal(t.TempDir())
	data := bytes.Repeat([]byte("0123456789"), 100)
	parts, err := PutParts(ctx, st, "x/", ".bin", bytes.NewReader(data), 300)
	if err != nil || len(parts) != 4 {
		t.Fatalf("parts %d %v", len(parts), err)
	}
	var out bytes.Buffer
	if err := ReadParts(ctx, st, parts, &out); err != nil || !bytes.Equal(out.Bytes(), data) {
		t.Fatalf("read back %d bytes %v", out.Len(), err)
	}
	parts[1].SHA256 = strings.Repeat("0", 64)
	if err := ReadParts(ctx, st, parts, &out); err == nil {
		t.Fatal("bad sha256 accepted")
	}
}

func TestOldDirsCleanup(t *testing.T) {
	root := t.TempDir()
	data := root + "/data"
	for _, d := range []string{data, data + ".before-restore-20261201T030000Z", root + "/binlog.before-restore-20261202T030000Z", root + "/other"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(data+".before-restore-20261201T030000Z/ibdata1", make([]byte, 100), 0o600)
	o := &OldDirs{}
	inst := []api.Instance{{Engine: api.EngineMySQL, Datadir: data}}
	got := o.Find(inst)
	if len(got) != 2 || got[0].Bytes != 100 || got[0].MovedAt.Day() != 1 {
		t.Fatalf("found %+v", got)
	}
	h := Cleanup{Dirs: o, Instances: func(context.Context) []api.Instance { return inst }}
	bad, _ := json.Marshal(api.RestoreCleanupParams{Paths: []string{root + "/other"}})
	if err := h.Precheck(context.Background(), api.Job{Params: bad}, nil); err == nil {
		t.Fatal("a directory no restore moved was accepted")
	}
	ok, _ := json.Marshal(api.RestoreCleanupParams{Paths: []string{got[0].Path}})
	if _, err := h.Run(context.Background(), api.Job{Params: ok}, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	if left := o.Find(inst); len(left) != 1 {
		t.Fatalf("left %+v", left)
	}
	if _, err := os.Stat(root + "/other"); err != nil {
		t.Fatal("other directory touched")
	}
}
