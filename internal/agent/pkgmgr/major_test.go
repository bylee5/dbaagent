package pkgmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSwitchRepo(t *testing.T) {
	ctx := context.Background()
	d, _ := newTestDnf(t)
	if err := d.EnsureRepo(ctx, "mysql84"); err != nil {
		t.Fatal(err)
	}
	// the family rule still holds for EnsureRepo
	if err := d.EnsureRepo(ctx, "mysql97"); !errors.Is(err, ErrFamilyConflict) {
		t.Fatalf("EnsureRepo across majors: %v", err)
	}
	exists := func(n string) bool { _, err := os.Stat(filepath.Join(d.ReposDir, n)); return err == nil }
	sw, err := d.SwitchRepo(ctx, "mysql84", "mysql97")
	if err != nil {
		t.Fatal(err)
	}
	if exists("mysql84.repo") || !exists("mysql97.repo") || !exists("mysql84.repo.major") {
		t.Fatal("after switch")
	}
	// the aside file is not a repository for dnf (.repo.major), so mysql97 alone is configured
	if have, _ := d.dbaRepos(); len(have) != 1 || have["mysql97"] == "" {
		t.Fatalf("configured: %v", have)
	}
	if err := sw.Undo(); err != nil {
		t.Fatal(err)
	}
	if !exists("mysql84.repo") || exists("mysql97.repo") || exists("mysql84.repo.major") {
		t.Fatal("after undo")
	}
	// switch for good, then drop the aside file
	sw, err = d.SwitchRepo(ctx, "mysql84", "mysql97")
	if err != nil {
		t.Fatal(err)
	}
	sw.Done()
	if exists("mysql84.repo.major") || !exists("mysql97.repo") {
		t.Fatal("after drop")
	}
	if _, err := d.SwitchRepo(ctx, "mysql97", "mongodb90"); err == nil {
		t.Fatal("switch across products")
	}
	if _, err := d.SwitchRepo(ctx, "mysql97", "missing"); err == nil {
		t.Fatal("missing target")
	}
	// a host without the old file (installed by hand) gets the new one
	if _, err := d.SwitchRepo(ctx, "mongosh2", "mongosh3"); err != nil || !exists("mongosh3.repo") {
		t.Fatalf("no old file: %v", err)
	}
}
