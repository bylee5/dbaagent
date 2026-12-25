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

func TestSettleSwitch(t *testing.T) {
	dir := t.TempDir()
	d := &Dnf{ReposDir: dir}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("["+name+"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	// put back: the new file goes, the old one comes back
	write("dba-agent1.repo.major")
	write("dba-agent2.repo")
	if err := d.SettleSwitch("dba-agent1", "dba-agent2", false); err != nil {
		t.Fatal(err)
	}
	if !exists("dba-agent1.repo") || exists("dba-agent2.repo") || exists("dba-agent1.repo.major") {
		t.Fatal("put back left the wrong files")
	}
	if err := d.SettleSwitch("dba-agent1", "dba-agent2", false); err == nil {
		t.Fatal("put back twice with no old file: no error")
	}
	// keep: the old file goes, twice is harmless
	_ = os.Rename(filepath.Join(dir, "dba-agent1.repo"), filepath.Join(dir, "dba-agent1.repo.major"))
	write("dba-agent2.repo")
	for i := 0; i < 2; i++ {
		if err := d.SettleSwitch("dba-agent1", "dba-agent2", true); err != nil {
			t.Fatal(err)
		}
	}
	if !exists("dba-agent2.repo") || exists("dba-agent1.repo.major") {
		t.Fatal("keep left the wrong files")
	}
	if err := d.SettleSwitch("../x", "dba-agent2", true); err == nil {
		t.Fatal("bad repository id accepted")
	}
}
