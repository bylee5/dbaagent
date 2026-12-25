package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bylee5/dbaagent/internal/catalog"
)

// Major upgrades (docs/major-upgrade.md 2.3, 4).

// RepoSwitcher moves a host from one repository of a family to another major's: the only way
// past EnsureRepo's family rule. The dnf provider implements it.
type RepoSwitcher interface {
	// SwitchRepo installs the definition of to in place of from.
	SwitchRepo(ctx context.Context, from, to string) (Switch, error)
}

// RepoSettler finishes a switch that outlived the process that started it (dba-agent's own
// major update restarts the agent): keep drops the old repository, otherwise the old one comes
// back and the new one goes. Doing it twice is harmless. The dnf provider implements it.
type RepoSettler interface {
	SettleSwitch(from, to string, keep bool) error
}

// Switch is a repository change in progress: Undo puts the old repository back, Done drops it
// once the upgrade is final.
type Switch struct {
	Undo func() error
	Done func()
}

// Extractor unpacks a build without installing it, so a check can run a newer program
// (mysqld --validate-config) before the upgrade. The dnf provider implements it.
type Extractor interface {
	// Extract downloads pkg from repoID and unpacks its files under dir.
	Extract(ctx context.Context, repoID string, pkg NEVRA, dir string) error
}

// SwitchRepo replaces the repository file of from with the one of to. The old file is kept
// aside (<from>.repo.major, which dnf does not read) until Done; Undo restores it and removes
// the new one.
func (d *Dnf) SwitchRepo(ctx context.Context, from, to string) (Switch, error) {
	if err := validRepoID(from); err != nil {
		return Switch{}, err
	}
	if catalog.Family(from) != catalog.Family(to) {
		return Switch{}, fmt.Errorf("%s and %s are not repositories of one product", from, to)
	}
	rf, err := d.fetch(ctx, to)
	if err != nil {
		return Switch{}, err
	}
	have, err := d.dbaRepos()
	if err != nil {
		return Switch{}, err
	}
	for other, file := range have {
		if other != from && other != to && catalog.Family(other) == catalog.Family(to) {
			return Switch{}, fmt.Errorf("%w: %s (%s) is configured too", ErrFamilyConflict, other, file)
		}
	}
	oldPath := have[from]
	aside := ""
	if oldPath != "" {
		aside = oldPath + ".major"
		if err := os.Rename(oldPath, aside); err != nil {
			return Switch{}, err
		}
	}
	newPath := filepath.Join(d.ReposDir, to+".repo")
	if err := writeFileAtomic(newPath, rf.Raw, 0o644); err != nil {
		if aside != "" {
			_ = os.Rename(aside, oldPath)
		}
		return Switch{}, err
	}
	undo := func() error {
		if err := os.Remove(newPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if aside != "" {
			return os.Rename(aside, oldPath)
		}
		return nil
	}
	done := func() {
		if aside != "" {
			_ = os.Remove(aside)
		}
	}
	return Switch{Undo: undo, Done: done}, nil
}

// SettleSwitch finishes SwitchRepo(from, to) by the file names it uses.
func (d *Dnf) SettleSwitch(from, to string, keep bool) error {
	if err := validRepoID(from); err != nil {
		return err
	}
	if err := validRepoID(to); err != nil {
		return err
	}
	aside := filepath.Join(d.ReposDir, from+".repo.major")
	if keep {
		if err := os.Remove(aside); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if _, err := os.Stat(aside); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s is gone: the old repository cannot come back", aside)
		}
		return err
	}
	if err := os.Remove(filepath.Join(d.ReposDir, to+".repo")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(aside, filepath.Join(d.ReposDir, from+".repo"))
}

// Extract downloads pkg with a private repository directory (nothing on the host changes) and
// unpacks it under dir with rpm2cpio | cpio.
func (d *Dnf) Extract(ctx context.Context, id string, pkg NEVRA, dir string) error {
	if err := validName(pkg.Name); err != nil {
		return err
	}
	rf, err := d.fetch(ctx, id)
	if err != nil {
		return err
	}
	repos, err := os.MkdirTemp(d.CacheDir, "repos-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(repos)
	if err := os.WriteFile(filepath.Join(repos, id+".repo"), rf.Raw, 0o644); err != nil {
		return err
	}
	dl := filepath.Join(dir, ".rpm")
	if err := os.MkdirAll(dl, 0o700); err != nil {
		return err
	}
	// install --downloadonly is in dnf itself (download needs dnf-plugins-core, which AL2023
	// does not have); it resolves the transaction but runs nothing
	if _, err := d.Run(ctx, "dnf", "-q", "-y", "--setopt=reposdir="+repos, "--setopt="+id+".gpgcheck=1",
		"install", "--downloadonly", "--downloaddir="+dl, pkg.String()); err != nil {
		return err
	}
	rpms, _ := filepath.Glob(filepath.Join(dl, pkg.Name+"-"+pkg.Version+"-*.rpm"))
	if len(rpms) == 0 {
		return fmt.Errorf("dnf left no %s rpm in %s", pkg.String(), dl)
	}
	// rpm -K checks the signature against the imported DBA key before anything is unpacked
	if _, err := d.Run(ctx, "rpm", "-K", rpms[0]); err != nil {
		return err
	}
	return unpack(ctx, rpms[0], dir)
}

func unpack(ctx context.Context, rpm, dir string) error {
	// rpm payloads leave out directories the package does not own (/usr/local/bin), and cpio -d
	// does not make them for symlinks: make every file's directory first
	list, err := exec.CommandContext(ctx, "rpm", "-qlp", rpm).Output()
	if err != nil {
		return fmt.Errorf("rpm -qlp %s: %v", filepath.Base(rpm), err)
	}
	for _, f := range strings.Split(string(list), "\n") {
		if strings.HasPrefix(f, "/") {
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755); err != nil {
				return err
			}
		}
	}
	r := exec.CommandContext(ctx, "rpm2cpio", rpm)
	c := exec.CommandContext(ctx, "cpio", "-idm", "--quiet", "--no-absolute-filenames")
	c.Dir = dir
	pipe, err := r.StdoutPipe()
	if err != nil {
		return err
	}
	c.Stdin = pipe
	var errb strings.Builder
	c.Stderr, r.Stderr = &errb, &errb
	if err := c.Start(); err != nil {
		return err
	}
	if err := r.Run(); err != nil {
		_ = c.Wait()
		return fmt.Errorf("rpm2cpio %s: %v %s", filepath.Base(rpm), err, lastLines(errb.String(), 5))
	}
	if err := c.Wait(); err != nil {
		return fmt.Errorf("cpio %s: %v %s", filepath.Base(rpm), err, lastLines(errb.String(), 5))
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = append([]string{"…"}, lines[len(lines)-n:]...)
	}
	return strings.Join(lines, "\n")
}
