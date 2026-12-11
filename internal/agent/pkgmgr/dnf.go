package pkgmgr

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/catalog"
)

// Provider is the package manager of one OS family (DESIGN 10).
type Provider interface {
	// EnsureRepo installs the repository definition, refusing a second major of a family.
	EnsureRepo(ctx context.Context, repoID string) error
	// Versions lists the builds of name in repoID, oldest first. It changes nothing on the host.
	Versions(ctx context.Context, repoID, name string) ([]NEVRA, error)
	// Install moves to exactly these builds: install, upgrade, or (with dnf 4) downgrade.
	// Callers decide beforehand whether a downgrade is allowed.
	Install(ctx context.Context, repoID string, pkgs ...NEVRA) error
	// Downgrade moves to these older builds.
	Downgrade(ctx context.Context, repoID string, pkgs ...NEVRA) error
	// Installed returns the installed build of name, or nil.
	Installed(ctx context.Context, name string) (*NEVRA, error)
}

// Runner runs a command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs commands with os/exec. A failure carries the last lines of output.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, &CmdError{Cmd: name + " " + strings.Join(args, " "), Err: err, Output: tail(out, 15)}
	}
	return out, nil
}

// CmdError is a failed command.
type CmdError struct {
	Cmd    string
	Err    error
	Output string
}

func (e *CmdError) Error() string {
	if e.Output == "" {
		return fmt.Sprintf("%s: %v", e.Cmd, e.Err)
	}
	return fmt.Sprintf("%s: %v\n%s", e.Cmd, e.Err, e.Output)
}

func (e *CmdError) Unwrap() error { return e.Err }

func tail(b []byte, n int) string {
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ErrFamilyConflict means another major of the same product is configured on the host.
var ErrFamilyConflict = errors.New("another repository of the same family is configured")

// Dnf manages packages on AL2023 / EL9 from the rpmbuilder S3 repositories.
type Dnf struct {
	// BaseURL is the repository root: <BaseURL>/repos/<id>.repo, <BaseURL>/yum/..., <BaseURL>/keys/...
	BaseURL  string
	ReposDir string // /etc/yum.repos.d
	CacheDir string // scratch space for query-only repository definitions
	HTTP     *http.Client
	Run      Runner
}

// NewDnf returns a Dnf with production defaults.
func NewDnf(baseURL, scratch string) *Dnf {
	return &Dnf{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		ReposDir: "/etc/yum.repos.d",
		CacheDir: scratch,
		HTTP:     &http.Client{Timeout: 30 * time.Second},
		Run:      ExecRunner,
	}
}

func validRepoID(id string) error {
	if id == "" || strings.ContainsAny(id, "/\\ .*?[]") || strings.HasPrefix(id, "-") {
		return fmt.Errorf("invalid repository id %q", id)
	}
	return nil
}

func validName(name string) error {
	if name == "" || strings.ContainsAny(name, "/\\ *?[]") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid package name %q", name)
	}
	return nil
}

// fetch downloads and validates <BaseURL>/repos/<id>.repo.
func (d *Dnf) fetch(ctx context.Context, id string) (repoFile, error) {
	if err := validRepoID(id); err != nil {
		return repoFile{}, err
	}
	if d.BaseURL == "" {
		return repoFile{}, errors.New("repo_base_url is not set in agent.yaml")
	}
	url := d.BaseURL + "/repos/" + id + ".repo"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return repoFile{}, err
	}
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return repoFile{}, fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return repoFile{}, fmt.Errorf("repository %s does not exist (%s: %s)", id, url, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return repoFile{}, fmt.Errorf("fetch %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return repoFile{}, fmt.Errorf("fetch %s: %w", url, err)
	}
	return parseRepoFile(id, data, d.BaseURL)
}

// dbaRepos maps the IDs of repositories served from BaseURL that are configured on the host
// to the file defining them.
func (d *Dnf) dbaRepos() (map[string]string, error) {
	files, err := filepath.Glob(filepath.Join(d.ReposDir, "*.repo"))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, id := range repoIDsServedFrom(b, d.BaseURL) {
			out[id] = f
		}
	}
	return out, nil
}

// EnsureRepo writes /etc/yum.repos.d/<id>.repo from the repository root. Only one major of a
// family may be configured: mysql84 and mysql97 ship the same package name, so with both a
// plain `dnf update` would cross majors (DESIGN 6.1).
func (d *Dnf) EnsureRepo(ctx context.Context, id string) error {
	rf, err := d.fetch(ctx, id)
	if err != nil {
		return err
	}
	have, err := d.dbaRepos()
	if err != nil {
		return err
	}
	for other, file := range have {
		if other != id && catalog.Family(other) == catalog.Family(id) {
			return fmt.Errorf("%w: %s (%s) is configured, so %s cannot be added; changing majors is a major_upgrade",
				ErrFamilyConflict, other, file, id)
		}
	}
	path := filepath.Join(d.ReposDir, id+".repo")
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, rf.Raw) {
		return nil
	}
	return writeFileAtomic(path, rf.Raw, 0o644)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dba-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

const qf = "%{name}|%{epoch}|%{version}|%{release}|%{arch}"

// Versions queries the repository with a private repository directory holding only its
// definition, so nothing on the host changes and any major can be listed.
func (d *Dnf) Versions(ctx context.Context, id, name string) ([]NEVRA, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	rf, err := d.fetch(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(d.CacheDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(d.CacheDir, "repos-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, id+".repo"), rf.Raw, 0o644); err != nil {
		return nil, err
	}
	out, err := d.Run(ctx, "dnf", "-q", "--refresh", "--setopt=reposdir="+dir,
		"repoquery", "--available", "--qf", qf+"\n", name)
	if err != nil {
		return nil, err
	}
	var vs []NEVRA
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.Contains(line, "|") {
			continue
		}
		n, err := parseQF(line)
		if err != nil {
			return nil, err
		}
		if n.Name != name || seen[n.String()] {
			continue
		}
		seen[n.String()] = true
		vs = append(vs, n)
	}
	sort.Slice(vs, func(i, j int) bool { return CompareEVR(vs[i], vs[j]) < 0 })
	return vs, nil
}

// Install moves to exactly pkgs from repoID (see Provider).
func (d *Dnf) Install(ctx context.Context, id string, pkgs ...NEVRA) error {
	return d.transact(ctx, "install", id, pkgs)
}

// Downgrade moves to older builds from repoID.
func (d *Dnf) Downgrade(ctx context.Context, id string, pkgs ...NEVRA) error {
	return d.transact(ctx, "downgrade", id, pkgs)
}

// transact runs one dnf transaction with only repoID enabled among the DBA repositories.
// OS repositories stay enabled for dependencies (libaio, python3 ...). Package signatures are
// always checked.
func (d *Dnf) transact(ctx context.Context, verb, id string, pkgs []NEVRA) error {
	args, err := d.command(ctx, verb, id, pkgs)
	if err != nil {
		return err
	}
	if _, err := d.Run(ctx, args[0], args[1:]...); err != nil {
		return err
	}
	return d.verify(ctx, verb, pkgs)
}

// Remove removes installed packages by name. Packages they required stay
// (clean_requirements_on_remove off): removing an exporter never takes a library with it.
func (d *Dnf) Remove(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return errors.New("no packages given")
	}
	args := []string{"-y", "--setopt=clean_requirements_on_remove=False", "remove"}
	for _, n := range names {
		if err := validName(n); err != nil {
			return err
		}
		args = append(args, n)
	}
	if _, err := d.Run(ctx, "dnf", args...); err != nil {
		return err
	}
	for _, n := range names {
		got, err := d.Installed(ctx, n)
		if err != nil {
			return err
		}
		if got != nil {
			return fmt.Errorf("dnf remove finished but %s is still installed", got)
		}
	}
	return nil
}

// InstallCommand prepares the repository and returns the dnf command line that would install
// pkgs, for a caller that must run it outside the agent (agent_update: the package replaces
// and restarts the agent while dnf runs).
func (d *Dnf) InstallCommand(ctx context.Context, id string, pkgs ...NEVRA) ([]string, error) {
	return d.command(ctx, "install", id, pkgs)
}

func (d *Dnf) command(ctx context.Context, verb, id string, pkgs []NEVRA) ([]string, error) {
	if len(pkgs) == 0 {
		return nil, errors.New("no packages given")
	}
	if err := d.EnsureRepo(ctx, id); err != nil {
		return nil, err
	}
	have, err := d.dbaRepos()
	if err != nil {
		return nil, err
	}
	args := []string{"dnf", "-y", "--setopt=install_weak_deps=False", "--setopt=" + id + ".gpgcheck=1"}
	others := make([]string, 0, len(have))
	for other := range have {
		if other != id {
			others = append(others, other)
		}
	}
	sort.Strings(others)
	for _, o := range others {
		args = append(args, "--disablerepo="+o)
	}
	args = append(args, "--enablerepo="+id, verb)
	for _, p := range pkgs {
		if err := validName(p.Name); err != nil {
			return nil, err
		}
		args = append(args, p.String())
	}
	return args, nil
}

// verify checks that dnf left exactly the requested builds installed.
func (d *Dnf) verify(ctx context.Context, verb string, pkgs []NEVRA) error {
	for _, p := range pkgs {
		got, err := d.Installed(ctx, p.Name)
		if err != nil {
			return err
		}
		if got == nil || !got.SameBuild(p) {
			g := "nothing"
			if got != nil {
				g = got.String()
			}
			hint := ""
			if verb == "install" && got != nil && CompareEVR(*got, p) > 0 {
				hint = " (a newer build is installed; use a downgrade)"
			}
			return fmt.Errorf("dnf %s finished but %s is installed instead of %s%s", verb, g, p, hint)
		}
	}
	return nil
}

// Installed returns the installed build of name, or nil if it is not installed.
func (d *Dnf) Installed(ctx context.Context, name string) (*NEVRA, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	out, err := d.Run(ctx, "rpm", "-q", "--qf", "%{NAME}|%{EPOCHNUM}|%{VERSION}|%{RELEASE}|%{ARCH}\n", name)
	if err != nil {
		if strings.Contains(string(out), "is not installed") {
			return nil, nil
		}
		return nil, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		n, err := parseQF(line)
		if err != nil {
			return nil, err
		}
		return &n, nil
	}
	return nil, nil
}
