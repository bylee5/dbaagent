// Package winpkg is the package provider on Windows (docs/windows-mssql.md 4.1). There is no
// package manager: the repositories are the rpmbuilder directories windows/<ID>/ with files
// <package>-<version>-x86_64.<msi|zip>, LATEST (the newest version) and SHA256SUMS
// (rpmbuilder windows/msi-lib.ps1). MSIs are installed with msiexec, zips are unpacked into a
// folder per version and run as a Windows service.
package winpkg

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// sql_exporter's places (rpmbuilder install-sql-exporter.ps1).
var (
	SQLExporterDir       = filepath.Join(programFiles(), "DBA", "sql_exporter")
	SQLExporterConfigDir = filepath.Join(programData(), "DBA", "sql_exporter")
	SQLExporterConfig    = filepath.Join(SQLExporterConfigDir, "sql_exporter.yml")
)

// WindowsExporterCollectors are the windows_exporter collectors the agent turns on.
const WindowsExporterCollectors = "cpu,cs,logical_disk,memory,net,os,service,system,mssql"

func programFiles() string {
	if p := os.Getenv("ProgramFiles"); p != "" {
		return p
	}
	return `C:\Program Files`
}

func programData() string {
	if p := os.Getenv("ProgramData"); p != "" {
		return p
	}
	return `C:\ProgramData`
}

// kind says how a package is installed.
type kind struct {
	ext string // msi or zip
	// display is the MSI's DisplayName in the Uninstall registry key (windows-exporter).
	display string
	// exe and versionArg read the installed version of an MSI that writes no Uninstall
	// DisplayVersion we can rely on: "<tool> <version>" (mssqltop).
	exe string
	// props are msiexec properties.
	props []string
	// service is the Windows service of a zip package.
	service string
}

var kinds = map[string]kind{
	"windows-exporter": {ext: "msi", display: "windows_exporter",
		props: []string{"LISTEN_PORT=9182", "ENABLED_COLLECTORS=" + WindowsExporterCollectors}},
	"mssqltop":     {ext: "msi", exe: filepath.Join(programFiles(), "mssqltop", "mssqltop.exe")},
	"sql-exporter": {ext: "zip", service: "sql_exporter"},
}

// Provider is pkgmgr.Provider on Windows.
type Provider struct {
	RepoBaseURL string
	// WorkDir holds downloads and msiexec logs (<state>\pkg).
	WorkDir string
	// Running is the agent's version: dba-agent's installed build.
	Running string
	// MSSQL returns the SQL Server version, "" when there is none: the "mssql" package.
	MSSQL  func(ctx context.Context) string
	Client *http.Client
	// Run runs msiexec and the tools' --version (pkgmgr.ExecRunner when nil).
	Run pkgmgr.Runner
	// sys does the Windows parts (registry, services); a fake in tests.
	sys system
}

// system is what the provider needs from Windows.
type system interface {
	// uninstallEntry finds the Uninstall key whose DisplayName is name: its version and
	// product code (the key name).
	uninstallEntry(name string) (version, productCode string, ok bool)
	// serviceBinary returns a service's command line, "" when there is no such service.
	serviceBinary(name string) string
	// ensureService creates or changes a LocalSystem auto-start service; it returns whether
	// the service was running before (and stops it for the change).
	ensureService(name, display, binPath string) (wasRunning bool, err error)
	startService(name string) error
	removeService(name string) error
}

func (p *Provider) run() pkgmgr.Runner {
	if p.Run != nil {
		return p.Run
	}
	return pkgmgr.ExecRunner
}

func (p *Provider) client() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	return &http.Client{Timeout: 15 * time.Minute}
}

func (p *Provider) base(repoID string) (string, error) {
	u, err := url.Parse(strings.TrimRight(p.RepoBaseURL, "/"))
	if err != nil || u.Host == "" {
		return "", errors.New("repo_base_url is not set")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")) {
		return "", errors.New("repo_base_url must be https")
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[0-9]$`).MatchString(repoID) {
		return "", fmt.Errorf("bad repository ID %q", repoID)
	}
	return u.String() + "/windows/" + repoID + "/", nil
}

func (p *Provider) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return resp, nil
}

// sums reads windows/<repo>/SHA256SUMS: file name → sha256.
func (p *Provider) sums(ctx context.Context, repoID string) (map[string]string, error) {
	base, err := p.base(repoID)
	if err != nil {
		return nil, err
	}
	resp, err := p.get(ctx, base+"SHA256SUMS")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && len(f[0]) == 64 {
			out[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return out, sc.Err()
}

// fileRe matches <name>-<version>-x86_64.<ext>.
func fileRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(name) + `-([0-9][0-9A-Za-z.]*)-x86_64\.(msi|zip)$`)
}

// EnsureRepo checks that the repository is one the agent knows on Windows.
func (p *Provider) EnsureRepo(_ context.Context, repoID string) error {
	if catalog.Package(repoID) == "" {
		return fmt.Errorf("unknown repository %s", repoID)
	}
	_, err := p.base(repoID)
	return err
}

// Versions lists the builds of name in windows/<repo>/, oldest first.
func (p *Provider) Versions(ctx context.Context, repoID, name string) ([]pkgmgr.NEVRA, error) {
	sums, err := p.sums(ctx, repoID)
	if err != nil {
		return nil, err
	}
	re := fileRe(name)
	var out []pkgmgr.NEVRA
	for f := range sums {
		if m := re.FindStringSubmatch(f); m != nil {
			out = append(out, pkgmgr.NEVRA{Name: name, Version: m[1], Arch: "x86_64"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return pkgmgr.Vercmp(out[i].Version, out[j].Version) < 0 })
	return out, nil
}

// Installed returns the installed build of name, or nil.
func (p *Provider) Installed(ctx context.Context, name string) (*pkgmgr.NEVRA, error) {
	nv := func(v string) *pkgmgr.NEVRA { return &pkgmgr.NEVRA{Name: name, Version: v, Arch: "x86_64"} }
	switch name {
	case catalog.AgentPackage:
		if p.Running == "" {
			return nil, nil
		}
		return nv(p.Running), nil
	case "mssql":
		if p.MSSQL == nil {
			return nil, nil
		}
		if v := p.MSSQL(ctx); v != "" {
			return nv(v), nil
		}
		return nil, nil
	}
	k, ok := kinds[name]
	if !ok || p.sys == nil {
		return nil, nil
	}
	switch {
	case k.display != "":
		v, _, ok := p.sys.uninstallEntry(k.display)
		if !ok {
			return nil, nil
		}
		return nv(threeParts(v)), nil
	case k.exe != "":
		if _, err := os.Stat(k.exe); err != nil {
			return nil, nil
		}
		out, err := p.run()(ctx, k.exe, "--version")
		if err != nil {
			return nil, fmt.Errorf("%s --version: %w", k.exe, err)
		}
		f := strings.Fields(string(out))
		if len(f) < 2 {
			return nil, fmt.Errorf("%s --version printed %q", k.exe, out)
		}
		return nv(f[len(f)-1]), nil
	case k.service != "":
		if v := versionFromBinary(p.sys.serviceBinary(k.service)); v != "" {
			return nv(v), nil
		}
	}
	return nil, nil
}

// threeParts cuts an MSI version 0.32.2.1000 to the release's 0.32.2.
func threeParts(v string) string {
	f := strings.Split(v, ".")
	if len(f) > 3 {
		f = f[:3]
	}
	return strings.Join(f, ".")
}

// versionFromBinary reads <dir>\sql_exporter\<version>\sql_exporter.exe from a command line.
func versionFromBinary(bin string) string {
	m := regexp.MustCompile(`(?i)[\\/]sql_exporter[\\/]([0-9][0-9A-Za-z.]*)[\\/]sql_exporter\.exe`).FindStringSubmatch(bin)
	if m == nil {
		return ""
	}
	return m[1]
}

// Install moves to these builds.
func (p *Provider) Install(ctx context.Context, repoID string, pkgs ...pkgmgr.NEVRA) error {
	for _, n := range pkgs {
		if err := p.install(ctx, repoID, n, false); err != nil {
			return err
		}
	}
	return nil
}

// Downgrade removes an MSI first (msiexec does not install an older version over a newer one).
func (p *Provider) Downgrade(ctx context.Context, repoID string, pkgs ...pkgmgr.NEVRA) error {
	for _, n := range pkgs {
		if err := p.install(ctx, repoID, n, true); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) install(ctx context.Context, repoID string, n pkgmgr.NEVRA, downgrade bool) error {
	k, ok := kinds[n.Name]
	if !ok {
		return fmt.Errorf("%s is not installed by the agent on Windows", n.Name)
	}
	if p.sys == nil {
		return errors.New("no Windows package support on this host")
	}
	file, err := p.download(ctx, repoID, n.Name, n.Version, k.ext)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	switch k.ext {
	case "msi":
		if downgrade {
			if err := p.remove(ctx, n.Name); err != nil {
				return err
			}
		}
		log := filepath.Join(p.WorkDir, n.Name+"-"+n.Version+"-install.log")
		args := append([]string{"/i", file, "/qn", "/norestart"}, k.props...)
		args = append(args, "/l*v", log)
		if _, err := p.run()(ctx, "msiexec.exe", args...); err != nil && !exitCode(err, 3010) {
			return fmt.Errorf("msiexec %s (log %s): %w", filepath.Base(file), log, err)
		}
	case "zip":
		if err := p.installZip(file, n.Version, k.service); err != nil {
			return err
		}
	}
	now, err := p.Installed(ctx, n.Name)
	if err != nil {
		return err
	}
	if now == nil || now.Version != n.Version {
		got := "nothing"
		if now != nil {
			got = now.Version
		}
		return fmt.Errorf("after the install %s %s is there, wanted %s", n.Name, got, n.Version)
	}
	return nil
}

// exitCode reports whether err is a command that ended with code (msiexec 3010: reboot
// needed, which the agent leaves to the operator).
func exitCode(err error, code int) bool {
	var ce *pkgmgr.CmdError
	if !errors.As(err, &ce) {
		return false
	}
	var ec interface{ ExitCode() int }
	return errors.As(ce.Err, &ec) && ec.ExitCode() == code
}

// download fetches windows/<repo>/<name>-<version>-x86_64.<ext> into WorkDir and checks it
// against SHA256SUMS.
func (p *Provider) download(ctx context.Context, repoID, name, version, ext string) (string, error) {
	file := name + "-" + version + "-x86_64." + ext
	sums, err := p.sums(ctx, repoID)
	if err != nil {
		return "", err
	}
	want, ok := sums[file]
	if !ok {
		return "", fmt.Errorf("%s is not in windows/%s/SHA256SUMS", file, repoID)
	}
	base, _ := p.base(repoID)
	resp, err := p.get(ctx, base+file)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(p.WorkDir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(p.WorkDir, file)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, 2<<30))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(dst)
		return "", fmt.Errorf("sha256 of %s is %s, SHA256SUMS says %s", file, got, want)
	}
	return dst, nil
}

// installZip unpacks sql_exporter into a folder per version (the old ones stay, for a quick
// way back), copies the vendor collector file the first time and points the service at the
// new exe. A service that ran is started again; a new one starts once SetupExporter writes
// its configuration.
func (p *Provider) installZip(file, version, service string) error {
	dir := filepath.Join(SQLExporterDir, version)
	if err := unzipFlat(file, dir); err != nil {
		return err
	}
	exe := filepath.Join(dir, "sql_exporter.exe")
	if _, err := os.Stat(exe); err != nil {
		return errors.New("the zip has no sql_exporter.exe")
	}
	if err := os.MkdirAll(SQLExporterConfigDir, 0o700); err != nil {
		return err
	}
	col := filepath.Join(SQLExporterConfigDir, "mssql_standard.collector.yml")
	if _, err := os.Stat(col); os.IsNotExist(err) {
		if b, err := os.ReadFile(filepath.Join(dir, "mssql_standard.collector.yml")); err == nil {
			if err := os.WriteFile(col, b, 0o600); err != nil {
				return err
			}
		}
	}
	bin := fmt.Sprintf(`"%s" -config.file="%s" -web.listen-address=:9399`, exe, SQLExporterConfig)
	was, err := p.sys.ensureService(service, "Prometheus SQL Exporter", bin)
	if err != nil {
		return err
	}
	if _, err := os.Stat(SQLExporterConfig); was && err == nil {
		return p.sys.startService(service)
	}
	return nil
}

// unzipFlat writes the zip's files into dir, dropping the zip's top folder.
func unzipFlat(file, dir string) error {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return err
	}
	defer zr.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		if i := strings.IndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		if name == "" || f.FileInfo().IsDir() {
			continue
		}
		dst := filepath.Join(dir, name)
		if !strings.HasPrefix(dst, filepath.Clean(dir)+string(os.PathSeparator)) {
			return fmt.Errorf("zip entry %q leaves the folder", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err == nil {
			_, err = io.Copy(out, io.LimitReader(rc, 1<<30))
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Remove uninstalls packages (exporter_remove, tool_remove). sql_exporter's configuration
// stays: it holds the account the next install reuses.
func (p *Provider) Remove(ctx context.Context, names ...string) error {
	for _, n := range names {
		if err := p.remove(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) remove(ctx context.Context, name string) error {
	k, ok := kinds[name]
	if !ok || p.sys == nil {
		return fmt.Errorf("%s is not removed by the agent on Windows", name)
	}
	switch {
	case k.service != "":
		if err := p.sys.removeService(k.service); err != nil {
			return err
		}
		return os.RemoveAll(SQLExporterDir)
	case k.display != "":
		_, code, ok := p.sys.uninstallEntry(k.display)
		if !ok {
			return nil
		}
		if _, err := p.run()(ctx, "msiexec.exe", "/x", code, "/qn", "/norestart"); err != nil && !exitCode(err, 3010) {
			return fmt.Errorf("msiexec /x %s: %w", code, err)
		}
		return nil
	default: // mssqltop: its product code is under its own name
		_, code, ok := p.sys.uninstallEntry(name)
		if !ok {
			return fmt.Errorf("%s: no Uninstall entry", name)
		}
		_, err := p.run()(ctx, "msiexec.exe", "/x", code, "/qn", "/norestart")
		return err
	}
}
