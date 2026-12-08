package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestVercmp(t *testing.T) {
	// from rpm's tests/rpmvercmp.at
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0}, {"1.0", "2.0", -1}, {"2.0", "1.0", 1},
		{"2.0.1", "2.0.1", 0}, {"2.0", "2.0.1", -1}, {"2.0.1", "2.0", 1},
		{"2.0.1a", "2.0.1a", 0}, {"2.0.1a", "2.0.1", 1}, {"2.0.1", "2.0.1a", -1},
		{"5.5p1", "5.5p1", 0}, {"5.5p1", "5.5p2", -1}, {"5.5p2", "5.5p1", 1},
		{"5.5p10", "5.5p10", 0}, {"5.5p1", "5.5p10", -1}, {"5.5p10", "5.5p1", 1},
		{"10xyz", "10.1xyz", -1}, {"10.1xyz", "10xyz", 1},
		{"xyz10", "xyz10", 0}, {"xyz10", "xyz10.1", -1}, {"xyz10.1", "xyz10", 1},
		{"xyz.4", "xyz.4", 0}, {"xyz.4", "8", -1}, {"8", "xyz.4", 1},
		{"xyz.4", "2", -1}, {"2", "xyz.4", 1},
		{"5.5p2", "5.6p1", -1}, {"5.6p1", "5.5p2", 1},
		{"5.6p1", "6.5p1", -1}, {"6.5p1", "5.6p1", 1},
		{"6.0.rc1", "6.0", 1}, {"6.0", "6.0.rc1", -1},
		{"10b2", "10a1", 1}, {"10a2", "10b2", -1},
		{"1.0aa", "1.0aa", 0}, {"1.0a", "1.0aa", -1}, {"1.0aa", "1.0a", 1},
		{"10.0001", "10.0001", 0}, {"10.0001", "10.1", 0}, {"10.1", "10.0001", 0},
		{"10.0001", "10.0039", -1}, {"10.0039", "10.0001", 1},
		{"4.999.9", "5.0", -1}, {"5.0", "4.999.9", 1},
		{"20101121", "20101121", 0}, {"20101121", "20101122", -1}, {"20101122", "20101121", 1},
		{"2_0", "2_0", 0}, {"2.0", "2_0", 0}, {"2_0", "2.0", 0},
		{"a", "a", 0}, {"a+", "a+", 0}, {"a+", "a_", 0}, {"a_", "a+", 0}, {"+a", "+a", 0},
		{"+a", "_a", 0}, {"_a", "+a", 0}, {"+_", "+_", 0}, {"_+", "+_", 0}, {"_+", "_+", 0},
		{"+", "_", 0}, {"_", "+", 0},
		{"1.0~rc1", "1.0~rc1", 0}, {"1.0~rc1", "1.0", -1}, {"1.0", "1.0~rc1", 1},
		{"1.0~rc1", "1.0~rc2", -1}, {"1.0~rc2", "1.0~rc1", 1},
		{"1.0~rc1~git123", "1.0~rc1~git123", 0}, {"1.0~rc1~git123", "1.0~rc1", -1}, {"1.0~rc1", "1.0~rc1~git123", 1},
		{"1.0^", "1.0^", 0}, {"1.0^", "1.0", 1}, {"1.0", "1.0^", -1},
		{"1.0^git1", "1.0^git1", 0}, {"1.0^git1", "1.0", 1}, {"1.0", "1.0^git1", -1},
		{"1.0^git1", "1.0^git2", -1}, {"1.0^git2", "1.0^git1", 1},
		{"1.0^git1", "1.01", -1}, {"1.01", "1.0^git1", 1},
		{"1.0^20160101", "1.0^20160101", 0}, {"1.0^20160101", "1.0.1", -1}, {"1.0.1", "1.0^20160101", 1},
		{"1.0^20160101^git1", "1.0^20160101^git1", 0}, {"1.0^20160102", "1.0^20160101^git1", 1},
		{"1.0^20160101^git1", "1.0^20160102", -1},
		{"1.0~rc1^git1", "1.0~rc1^git1", 0}, {"1.0~rc1^git1", "1.0~rc1", 1}, {"1.0~rc1", "1.0~rc1^git1", -1},
		{"1.0^git1~pre", "1.0^git1~pre", 0}, {"1.0^git1", "1.0^git1~pre", 1}, {"1.0^git1~pre", "1.0^git1", -1},
		// rpmbuilder versions
		{"8.4.13", "8.4.13.1", -1}, {"9.7.4", "26.10.0", -1}, {"1.DBA", "2.DBA", -1}, {"10.DBA", "9.DBA", 1},
	}
	for _, c := range cases {
		if got := Vercmp(c.a, c.b); got != c.want {
			t.Errorf("Vercmp(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestNEVRA(t *testing.T) {
	n, err := parseQF("mysql|2|8.4.13|1.DBA|x86_64")
	if err != nil {
		t.Fatal(err)
	}
	if n.String() != "mysql-2:8.4.13-1.DBA.x86_64" || n.EVR() != "2:8.4.13-1.DBA" {
		t.Fatalf("got %s / %s", n, n.EVR())
	}
	for _, v := range []string{"8.4.13", "8.4.13-1.DBA", "2:8.4.13-1.DBA"} {
		if !n.MatchVersion(v) {
			t.Errorf("%s should match %s", n, v)
		}
	}
	for _, v := range []string{"8.4", "1:8.4.13-1.DBA", "8.4.13-2.DBA", ""} {
		if n.MatchVersion(v) {
			t.Errorf("%s should not match %s", n, v)
		}
	}
	if m, _ := parseQF("x|(none)|1|1|noarch"); m.EVR() != "1-1" {
		t.Errorf("no epoch: %s", m.EVR())
	}
	if CompareEVR(NEVRA{Epoch: "2", Version: "1", Release: "1"}, NEVRA{Version: "9", Release: "1"}) <= 0 {
		t.Error("epoch must win")
	}
}

const base = "https://dba-repo.s3.ap-northeast-2.amazonaws.com"

func goodRepo(id string) string {
	return fmt.Sprintf(`# %[1]s : 사내 DBA 패키지 저장소 (al2023/x86_64)
[%[1]s]
name=DBA %[1]s (al2023 x86_64)
baseurl=%[2]s/yum/al2023/x86_64/%[1]s/
enabled=1
gpgcheck=1
gpgkey=%[2]s/keys/RPM-GPG-KEY-DBA
metadata_expire=1h
`, id, base)
}

func TestParseRepoFile(t *testing.T) {
	if _, err := parseRepoFile("mysql84", []byte(goodRepo("mysql84")), base); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"other section": goodRepo("mysql97"),
		"gpgcheck=0":    strings.Replace(goodRepo("mysql84"), "gpgcheck=1", "gpgcheck=0", 1),
		"no gpgcheck":   strings.Replace(goodRepo("mysql84"), "gpgcheck=1\n", "", 1),
		"foreign url":   strings.Replace(goodRepo("mysql84"), "baseurl="+base, "baseurl=https://evil.example", 1),
		"foreign key":   strings.Replace(goodRepo("mysql84"), "gpgkey="+base, "gpgkey=https://evil.example", 1),
		"sslverify":     goodRepo("mysql84") + "sslverify=0\n",
		"two sections":  goodRepo("mysql84") + "[x]\nbaseurl=" + base + "/x/\n",
		"prefix trick":  strings.ReplaceAll(goodRepo("mysql84"), base+"/", base+".evil.example/"),
	}
	for name, data := range bad {
		if _, err := parseRepoFile("mysql84", []byte(data), base); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// fakeDnf serves .repo files and records commands.
type fakeDnf struct {
	cmds      []string
	installed map[string]string // name -> qf line
	query     string
}

func (f *fakeDnf) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.cmds = append(f.cmds, name+" "+strings.Join(args, " "))
	switch name {
	case "rpm":
		pkg := args[len(args)-1]
		if l, ok := f.installed[pkg]; ok {
			return []byte(l + "\n"), nil
		}
		return []byte("package " + pkg + " is not installed\n"), errors.New("exit status 1")
	case "dnf":
		if args[len(args)-1] == "mysql" && strings.Contains(strings.Join(args, " "), "repoquery") {
			return []byte(f.query), nil
		}
		// install: pretend the requested build got installed
		spec := args[len(args)-1]
		if strings.HasPrefix(spec, "mysql-") {
			f.installed["mysql"] = "mysql|2|" + strings.TrimSuffix(strings.TrimPrefix(spec, "mysql-2:"), ".x86_64")
			f.installed["mysql"] = strings.Replace(f.installed["mysql"], "-", "|", 1) + "|x86_64"
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected %s", name)
}

func newTestDnf(t *testing.T) (*Dnf, *fakeDnf) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), ".repo")
		if id == "missing" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, strings.ReplaceAll(goodRepo(id), base, "http://"+r.Host))
	}))
	t.Cleanup(srv.Close)
	f := &fakeDnf{installed: map[string]string{}}
	d := NewDnf(srv.URL, t.TempDir())
	d.ReposDir = t.TempDir()
	d.Run = f.run
	return d, f
}

func TestDnfVersionsChangesNothing(t *testing.T) {
	d, f := newTestDnf(t)
	f.query = "mysql|2|8.4.9|1.DBA|x86_64\nmysql|2|8.4.13|1.DBA|x86_64\nmysql|2|8.4.10|2.DBA|x86_64\nmysql-libs|2|8.4.9|1.DBA|x86_64\n\n"
	vs, err := d.Versions(context.Background(), "mysql84", "mysql")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range vs {
		got = append(got, v.EVR())
	}
	if strings.Join(got, " ") != "2:8.4.9-1.DBA 2:8.4.10-2.DBA 2:8.4.13-1.DBA" {
		t.Fatalf("versions: %v", got)
	}
	if ents, _ := os.ReadDir(d.ReposDir); len(ents) != 0 {
		t.Fatalf("Versions wrote to the repos dir: %v", ents)
	}
	if !strings.Contains(f.cmds[0], "--setopt=reposdir=") {
		t.Fatalf("query must use a private reposdir: %s", f.cmds[0])
	}
	if _, err := d.Versions(context.Background(), "missing", "mysql"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing repo: %v", err)
	}
}

func TestDnfInstall(t *testing.T) {
	d, f := newTestDnf(t)
	ctx := context.Background()
	// a non-DBA repo and another DBA repo of a different family
	os.WriteFile(filepath.Join(d.ReposDir, "amazonlinux.repo"), []byte("[amazonlinux]\nbaseurl=https://cdn.amazonlinux.com/\n"), 0o644)
	if err := d.EnsureRepo(ctx, "mysqlsh"); err != nil {
		t.Fatal(err)
	}
	want := NEVRA{Name: "mysql", Epoch: "2", Version: "8.4.13", Release: "1.DBA", Arch: "x86_64"}
	if err := d.Install(ctx, "mysql84", want); err != nil {
		t.Fatal(err)
	}
	var install string
	for _, c := range f.cmds {
		if strings.Contains(c, " install ") {
			install = c
		}
	}
	for _, s := range []string{"--disablerepo=mysqlsh", "--enablerepo=mysql84", "mysql84.gpgcheck=1", "mysql-2:8.4.13-1.DBA.x86_64"} {
		if !strings.Contains(install, s) {
			t.Errorf("install command lacks %q: %s", s, install)
		}
	}
	if strings.Contains(install, "amazonlinux") || strings.Contains(install, "disablerepo=*") {
		t.Errorf("OS repositories must stay enabled: %s", install)
	}
	if _, err := os.Stat(filepath.Join(d.ReposDir, "mysql84.repo")); err != nil {
		t.Fatal(err)
	}
	// a second major of the same family is refused
	if err := d.EnsureRepo(ctx, "mysql97"); !errors.Is(err, ErrFamilyConflict) {
		t.Fatalf("mysql97 next to mysql84: %v", err)
	}
	// dnf "succeeds" but leaves a newer build: reported
	f.installed["mysql"] = "mysql|2|8.4.14|1.DBA|x86_64"
	old := want
	old.Version = "8.4.12"
	f.cmds = nil
	d.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "dnf" {
			return nil, nil
		}
		return f.run(ctx, name, args...)
	}
	if err := d.Install(ctx, "mysql84", old); err == nil || !strings.Contains(err.Error(), "use a downgrade") {
		t.Fatalf("install of older build: %v", err)
	}
	if n, err := d.Installed(ctx, "mongodb"); n != nil || err != nil {
		t.Fatalf("not installed: %v %v", n, err)
	}
}

func TestCompat(t *testing.T) {
	rules := []api.CompatRule{
		{ServerPackage: "mysql", Series: api.CompatAny, ToolRepo: "mysqlsh", ToolPackage: "mysql-shell"},
		{ServerPackage: "mongodb", Series: "8.3", ToolRepo: "mongodb-tools100", ToolPackage: "mongodb-tools", MinToolVersion: "100.12.0"},
		{ServerPackage: "mongodb", Series: "9", ToolRepo: "mongodb-tools100", ToolPackage: "mongodb-tools", MinToolVersion: "100.13.0"},
		{ServerPackage: "mongodb", Series: "9.0", ToolRepo: "mongodb-tools100", ToolPackage: "mongodb-tools", MinToolVersion: "100.14.0"},
	}
	for _, c := range []struct{ pkg, ver, series string }{
		{"mysql", "8.4.13", "*"}, {"mongodb", "8.3.2", "8.3"}, {"mongodb", "9.0.1", "9.0"},
		{"mongodb", "9.1.0", "9"}, {"mongodb", "8.30.0", ""}, {"postgresql", "17.1", ""},
	} {
		r, ok := CompatRule(rules, c.pkg, c.ver)
		if got := map[bool]string{true: r.Series, false: ""}[ok]; got != c.series {
			t.Errorf("%s %s: rule %q, want %q", c.pkg, c.ver, got, c.series)
		}
	}
	shell := func(v string) NEVRA {
		return NEVRA{Name: "mysql-shell", Epoch: "2", Version: v, Release: "1.DBA", Arch: "x86_64"}
	}
	srv := func(v string) NEVRA { return NEVRA{Name: "mysql", Epoch: "2", Version: v, Release: "1.DBA"} }
	tools := []NEVRA{shell("9.6.0"), shell("9.7.1")}
	for _, c := range []struct {
		server string
		ok     bool
		tool   string
	}{
		{"8.4.13", true, "mysql-shell-2:9.7.1-1.DBA"},
		{"9.7.1", true, "mysql-shell-2:9.7.1-1.DBA"},
		{"9.7.1.1", true, "mysql-shell-2:9.7.1-1.DBA"}, // emergency release: x.y.z is enough
		{"9.7.2", false, ""},
		{"26.10.0", false, ""},
	} {
		got := EvaluateCompat(rules[0], srv(c.server), tools)
		if got.OK != c.ok || got.Tool != c.tool {
			t.Errorf("mysql %s: %+v", c.server, got)
		}
		if !got.OK && !strings.Contains(got.Reason, "mysql-shell >= ") {
			t.Errorf("reason: %q", got.Reason)
		}
	}
}
