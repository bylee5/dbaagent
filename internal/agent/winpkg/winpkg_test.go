package winpkg

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
)

type fakeSys struct {
	entries  map[string][2]string // display name → version, product code
	services map[string]string    // name → binary
	running  map[string]bool
	started  []string
}

func (f *fakeSys) uninstallEntry(n string) (string, string, bool) {
	e, ok := f.entries[n]
	return e[0], e[1], ok
}
func (f *fakeSys) serviceBinary(n string) string { return f.services[n] }
func (f *fakeSys) ensureService(n, _, bin string) (bool, error) {
	was := f.running[n]
	f.services[n], f.running[n] = bin, false
	return was, nil
}
func (f *fakeSys) startService(n string) error {
	f.running[n] = true
	f.started = append(f.started, n)
	return nil
}
func (f *fakeSys) removeService(n string) error {
	delete(f.services, n)
	return nil
}

func repoServer(t *testing.T, files map[string][]byte) string {
	t.Helper()
	var sums strings.Builder
	for repoFile, b := range files {
		s := sha256.Sum256(b)
		sums.WriteString(hex.EncodeToString(s[:]) + "  " + filepath.Base(repoFile) + "\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
			w.Write([]byte(sums.String()))
			return
		}
		b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func zipOf(t *testing.T, top string, files map[string]string) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for n, c := range files {
		w, _ := z.Create(top + "/" + n)
		w.Write([]byte(c))
	}
	z.Close()
	return b.Bytes()
}

func TestVersionsAndMSI(t *testing.T) {
	url := repoServer(t, map[string][]byte{
		"windows/windows-exporter0/windows-exporter-0.31.3-x86_64.msi": []byte("msi 0.31.3"),
		"windows/windows-exporter0/windows-exporter-0.32.2-x86_64.msi": []byte("msi 0.32.2"),
		"windows/windows-exporter0/windows-exporter-0.9.0-x86_64.msi":  []byte("msi 0.9.0"),
	})
	sys := &fakeSys{entries: map[string][2]string{}, services: map[string]string{}, running: map[string]bool{}}
	var ran [][]string
	p := &Provider{RepoBaseURL: url, WorkDir: t.TempDir(), sys: sys, Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, append([]string{name}, args...))
		sys.entries["windows_exporter"] = [2]string{"0.32.2.1000", "{GUID-1}"} // the MSI installed it
		return nil, nil
	}}
	ctx := context.Background()
	vs, err := p.Versions(ctx, "windows-exporter0", "windows-exporter")
	if err != nil || len(vs) != 3 || vs[0].Version != "0.9.0" || vs[2].Version != "0.32.2" || vs[2].EVR() != "0.32.2" {
		t.Fatalf("versions %+v %v", vs, err)
	}
	if n, _ := p.Installed(ctx, "windows-exporter"); n != nil {
		t.Fatal("installed before the install")
	}
	if err := p.Install(ctx, "windows-exporter0", vs[2]); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 || ran[0][0] != "msiexec.exe" || ran[0][1] != "/i" || !strings.Contains(strings.Join(ran[0], " "), "ENABLED_COLLECTORS="+WindowsExporterCollectors) {
		t.Fatalf("ran %q", ran)
	}
	if n, _ := p.Installed(ctx, "windows-exporter"); n == nil || n.Version != "0.32.2" {
		t.Fatalf("installed %+v", n)
	}
	if err := p.Install(ctx, "windows-exporter0", pkgmgr.NEVRA{Name: "windows-exporter", Version: "9.9.9"}); err == nil {
		t.Fatal("a build that is not in SHA256SUMS installed")
	}
	if err := (&Provider{RepoBaseURL: "http://repo.example", sys: sys}).EnsureRepo(ctx, "windows-exporter0"); err == nil {
		t.Fatal("http repository accepted")
	}
}

func TestSQLExporterZip(t *testing.T) {
	dir := t.TempDir()
	SQLExporterDir, SQLExporterConfigDir = filepath.Join(dir, "DBA", "sql_exporter"), filepath.Join(dir, "conf")
	SQLExporterConfig = filepath.Join(SQLExporterConfigDir, "sql_exporter.yml")
	z := zipOf(t, "sql_exporter-0.17.0.windows-amd64", map[string]string{"sql_exporter.exe": "exe", "mssql_standard.collector.yml": "collector", "sql_exporter.yml": "vendor"})
	url := repoServer(t, map[string][]byte{"windows/sql-exporter0/sql-exporter-0.17.0-x86_64.zip": z})
	sys := &fakeSys{entries: map[string][2]string{}, services: map[string]string{}, running: map[string]bool{}}
	p := &Provider{RepoBaseURL: url, WorkDir: filepath.Join(dir, "work"), sys: sys}
	ctx := context.Background()
	if err := p.Install(ctx, "sql-exporter0", pkgmgr.NEVRA{Name: "sql-exporter", Version: "0.17.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(SQLExporterDir, "0.17.0", "sql_exporter.exe")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(SQLExporterConfigDir, "mssql_standard.collector.yml")); string(b) != "collector" {
		t.Fatalf("collector %q", b)
	}
	if len(sys.started) != 0 {
		t.Fatal("started without a configuration")
	}
	if n, _ := p.Installed(ctx, "sql-exporter"); n == nil || n.Version != "0.17.0" {
		t.Fatalf("installed %+v (binary %s)", n, sys.services["sql_exporter"])
	}
	// an update of a running exporter with its configuration starts it again
	os.WriteFile(SQLExporterConfig, []byte("cfg"), 0o600)
	sys.running["sql_exporter"] = true
	z2 := zipOf(t, "x", map[string]string{"sql_exporter.exe": "exe2"})
	p.RepoBaseURL = repoServer(t, map[string][]byte{"windows/sql-exporter0/sql-exporter-0.18.0-x86_64.zip": z2})
	if err := p.Install(ctx, "sql-exporter0", pkgmgr.NEVRA{Name: "sql-exporter", Version: "0.18.0"}); err != nil {
		t.Fatal(err)
	}
	if len(sys.started) != 1 || !strings.Contains(sys.services["sql_exporter"], `0.18.0\sql_exporter.exe`) && !strings.Contains(sys.services["sql_exporter"], "0.18.0/sql_exporter.exe") {
		t.Fatalf("started %v binary %s", sys.started, sys.services["sql_exporter"])
	}
}

func TestVersionFromBinary(t *testing.T) {
	for bin, want := range map[string]string{
		`"C:\Program Files\DBA\sql_exporter\0.17.0\sql_exporter.exe" -config.file="C:\x.yml"`: "0.17.0",
		`C:\other\sql_exporter.exe`: "",
	} {
		if got := versionFromBinary(bin); got != want {
			t.Errorf("%s → %q, want %q", bin, got, want)
		}
	}
}

var _ interface {
	pkgmgr.Provider
	Remove(ctx context.Context, names ...string) error
} = (*Provider)(nil)
