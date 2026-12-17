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
	if _, err := d.Run(ctx, "dnf", "-q", "--setopt=reposdir="+repos, "--setopt="+id+".gpgcheck=1",
		"download", "--destdir", dl, pkg.String()); err != nil {
		return err
	}
	rpms, _ := filepath.Glob(filepath.Join(dl, pkg.Name+"-*.rpm"))
	if len(rpms) == 0 {
		return fmt.Errorf("dnf download left no %s rpm in %s", pkg.Name, dl)
	}
	// rpm -K checks the signature against the imported DBA key before anything is unpacked
	if _, err := d.Run(ctx, "rpm", "-K", rpms[0]); err != nil {
		return err
	}
	return unpack(ctx, rpms[0], dir)
}

func unpack(ctx context.Context, rpm, dir string) error {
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
		return fmt.Errorf("rpm2cpio %s: %v %s", filepath.Base(rpm), err, errb.String())
	}
	if err := c.Wait(); err != nil {
		return fmt.Errorf("cpio %s: %v %s", filepath.Base(rpm), err, errb.String())
	}
	return nil
}
