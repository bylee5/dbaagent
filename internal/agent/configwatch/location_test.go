package configwatch

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// TestLocations: the policy's location decides where the copies go (docs/conf-backup-redesign.md
// 8); a local-only copy travels with its report, and moving the copies starts the file's
// history again where they go now.
func TestLocations(t *testing.T) {
	f := setup(t)
	bucket := f.s3.Store(t, "b")
	localDir := filepath.Join(t.TempDir(), "conf")
	local, err := s3store.NewLocal(localDir)
	if err != nil {
		t.Fatal(err)
	}
	pol := api.ConfPolicy{Enabled: true, Location: api.LocationLocal, LocalPath: localDir}
	f.w.Policy = func() api.ConfPolicy { return pol }
	f.w.Stores = func(_ context.Context, p api.ConfPolicy) ([]Store, error) {
		var out []Store
		if p.LocationOf() != api.LocationS3 {
			out = append(out, Store{S: local, Location: api.LocationLocal, Dir: localDir})
		}
		if p.LocationOf() != api.LocationLocal {
			out = append(out, Store{S: bucket, Location: api.LocationS3, Storage: p.Storage})
		}
		return out, nil
	}
	ctx := context.Background()
	f.write(t, "[mysqld]\nport=3306\npassword=pw\n")
	r := f.check(t)
	if _, err := local.Get(ctx, r.Key); err != nil {
		t.Fatalf("local copy: %v", err)
	}
	if _, ok := f.s3.Get("b", r.Key); ok {
		t.Fatal("a local-only copy went to the bucket")
	}
	ch := f.reports[len(f.reports)-1]
	if ch.Location != api.LocationLocal || ch.LocalPath != localDir || ch.Copy == nil || ch.Copy.Key != r.Key ||
		ch.Copy.Content != "[mysqld]\nport=3306\npassword= ***\n" {
		t.Fatalf("report %+v", ch)
	}
	if !f.w.InUse(r.Key) || f.w.InUse("backups/other") {
		t.Fatal("in use")
	}

	// both: the next change goes to both, without the copy in its report
	pol.Location, pol.Storage = api.LocationBoth, "archive"
	f.now = f.now.Add(time.Minute)
	f.write(t, "[mysqld]\nport=3307\npassword=pw\n")
	r = f.check(t)
	if _, err := local.Get(ctx, r.Key); err != nil {
		t.Fatalf("local copy: %v", err)
	}
	f.snapshot(t, r.Key)
	ch = f.reports[len(f.reports)-1]
	if ch.Location != api.LocationBoth || ch.Storage != "archive" || ch.LocalPath != localDir || ch.Copy != nil || ch.Change != api.ConfigModified {
		t.Fatalf("report %+v", ch)
	}

	// s3 only, a day later: the last copy is in the bucket, so current.json is rewritten there
	pol.Location, pol.Storage = api.LocationS3, ""
	f.now = f.now.Add(25 * time.Hour)
	n := len(f.reports)
	f.check(t)
	if len(f.reports) != n {
		t.Fatalf("unchanged file reported: %+v", f.reports[n:])
	}
	if s := f.snapshot(t, prefix+"current.json"); !s.CheckedAt.Equal(f.now) {
		t.Fatalf("current %+v", s)
	}

	// local again with the copies only in the bucket gone from it: the history starts again locally
	pol.Location = api.LocationLocal
	f.now = f.now.Add(25 * time.Hour)
	_ = local.Delete(ctx, []string{r.Key})
	f.check(t)
	ch = f.reports[len(f.reports)-1]
	if ch.Change != api.ConfigInitial || ch.Location != api.LocationLocal || ch.Copy == nil {
		t.Fatalf("restart %+v", ch)
	}

	// a manual copy follows the policy too
	cs, err := f.w.Snapshots(ctx, nil, api.ConfManual, "cb-1")
	if err != nil || len(cs) != 1 {
		t.Fatalf("snapshots %+v %v", cs, err)
	}
	ch = f.reports[len(f.reports)-1]
	if ch.Kind != api.ConfManual || ch.Location != api.LocationLocal || ch.Copy == nil || ch.Copy.SetID != "cb-1" {
		t.Fatalf("manual %+v", ch)
	}
	if _, err := local.Get(ctx, cs[0].Ref.Key); err != nil {
		t.Fatal(err)
	}
}
