package pkgmgr

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDnfIntegration runs real dnf against a signed test repository; test/linux/run.sh pkgmgr
// sets it up in an AL2023 container. Skipped elsewhere.
func TestDnfIntegration(t *testing.T) {
	base := os.Getenv("DBA_TEST_DNF_BASE")
	if base == "" {
		t.Skip("DBA_TEST_DNF_BASE not set (run test/linux/run.sh pkgmgr)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	d := NewDnf(base, t.TempDir())
	b := func(ver string) NEVRA {
		return NEVRA{Name: "mysql", Epoch: "2", Version: ver, Release: "1.DBA", Arch: "x86_64"}
	}

	vs, err := d.Versions(ctx, "mysql84", "mysql")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 || vs[0].EVR() != "2:8.4.12-1.DBA" || vs[1].EVR() != "2:8.4.13-1.DBA" {
		t.Fatalf("mysql84 versions: %v", vs)
	}
	if _, err := os.Stat("/etc/yum.repos.d/mysql84.repo"); !os.IsNotExist(err) {
		t.Fatal("Versions wrote a repo file")
	}
	if vs, err := d.Versions(ctx, "mysql97", "mysql"); err != nil || len(vs) != 1 {
		t.Fatalf("mysql97 versions: %v %v", vs, err)
	}
	if _, err := d.Versions(ctx, "nope0", "x"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing repo: %v", err)
	}

	// install pulls jq from the OS repositories: they stay enabled
	if err := d.Install(ctx, "mysql84", b("8.4.12")); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("rpm", "-q", "jq").Run(); err != nil {
		t.Fatal("dependency from the OS repository was not installed")
	}
	if cur, err := os.ReadFile("/etc/yum.repos.d/mysql84.repo"); err != nil || !strings.Contains(string(cur), "gpgcheck=1") {
		t.Fatalf("repo file: %v %s", err, cur)
	}
	if err := d.Install(ctx, "mysql84", b("8.4.13")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	// dnf moves to exactly the requested build, also downwards; handlers decide whether a
	// downgrade is allowed before calling Install
	if err := d.Install(ctx, "mysql84", b("8.4.12")); err != nil {
		t.Fatalf("install of an older build: %v", err)
	}
	if err := d.Install(ctx, "mysql84", b("8.4.13")); err != nil {
		t.Fatal(err)
	}
	if err := d.Downgrade(ctx, "mysql84", b("8.4.12")); err != nil {
		t.Fatalf("downgrade: %v", err)
	}
	if n, err := d.Installed(ctx, "mysql"); err != nil || n == nil || n.EVR() != "2:8.4.12-1.DBA" {
		t.Fatalf("installed: %v %v", n, err)
	}
	if b, _ := os.ReadFile("/opt/mysql/VERSION"); strings.TrimSpace(string(b)) != "8.4.12" {
		t.Fatalf("payload: %q", b)
	}

	// another major of the same family cannot be configured next to mysql84
	if err := d.EnsureRepo(ctx, "mysql97"); !errors.Is(err, ErrFamilyConflict) {
		t.Fatalf("mysql97: %v", err)
	}
	// a different family can, and an install from it leaves mysql84 alone
	if err := d.Install(ctx, "mysqlsh", NEVRA{Name: "mysql-shell", Epoch: "2", Version: "9.7.1", Release: "1.DBA", Arch: "x86_64"}); err != nil {
		t.Fatal(err)
	}

	// unsigned packages are refused
	err = d.Install(ctx, "unsigned0", NEVRA{Name: "unsigned-pkg", Epoch: "2", Version: "1.0", Release: "1.DBA", Arch: "x86_64"})
	if err == nil {
		t.Fatal("unsigned package installed")
	}
	t.Logf("unsigned package refused: %v", firstLine(err.Error()))
	if n, _ := d.Installed(ctx, "unsigned-pkg"); n != nil {
		t.Fatal("unsigned package is installed")
	}
	if n, err := d.Installed(ctx, "no-such-package"); n != nil || err != nil {
		t.Fatalf("not installed: %v %v", n, err)
	}
	ents, _ := filepath.Glob("/etc/yum.repos.d/*.repo")
	t.Logf("repo files: %v", ents)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
