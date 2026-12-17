package major

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
)

// Swap is an engine package replaced by another major's (docs/major-upgrade.md 5.1 steps 4-7).
type Swap struct {
	// Back puts the old major back: the new package out, the old repository and package in,
	// the old configuration files. Call it only while the new server has not changed the data.
	Back func(ctx context.Context) error
	// Done drops what Back would need, once the upgrade is final.
	Done func()
}

// Replace swaps the stopped server's package for the target major. The configuration files are
// copied aside first: rpm removes an unchanged %config file and renames a changed one to
// .rpmsave. After the target is installed they are put back, and the target's own defaults
// kept as <file>.rpmnew. The data directory is not in the packages, so it stays.
func Replace(ctx context.Context, pm pkgmgr.Provider, t Target, files []string, prog jobrunner.Progress) (Swap, error) {
	rm, ok := pm.(pkgjobs.Remover)
	if !ok {
		return Swap{}, errors.New("the package manager cannot remove packages")
	}
	sr, ok := pm.(pkgmgr.RepoSwitcher)
	if !ok {
		return Swap{}, errors.New("the package manager cannot switch repositories")
	}
	aside := filepath.Join(t.Dir, "conf")
	if err := os.MkdirAll(aside, 0o700); err != nil {
		return Swap{}, err
	}
	saved := map[string]string{} // file -> its copy
	for i, f := range files {
		if _, err := os.Stat(f); errors.Is(err, os.ErrNotExist) {
			continue
		}
		cp := filepath.Join(aside, fmt.Sprintf("%d-%s", i, filepath.Base(f)))
		if err := copyKeeping(f, cp); err != nil {
			return Swap{}, fmt.Errorf("saving %s: %w", f, err)
		}
		saved[f] = cp
	}
	putBack := func(keepNew bool) error {
		var errs []error
		for f, cp := range saved {
			if keepNew {
				if cur, err := os.ReadFile(f); err == nil {
					if old, _ := os.ReadFile(cp); !bytes.Equal(cur, old) {
						errs = append(errs, os.Rename(f, f+".rpmnew"))
					}
				}
			}
			errs = append(errs, copyKeeping(cp, f))
			// rpm's own copy of a changed file, now the same as the one put back
			_ = os.Remove(f + ".rpmsave")
		}
		return errors.Join(errs...)
	}
	reinstallOld := func(ctx context.Context) error {
		if err := pm.Install(ctx, t.FromRepo, t.From); err != nil {
			return fmt.Errorf("reinstalling %s: %w", t.From, err)
		}
		return putBack(false)
	}

	prog("removing "+t.From.String()+" (the data stays)", 0.4)
	if err := rm.Remove(ctx, t.Package); err != nil {
		// dnf remove is one transaction: on failure the package is still there
		return Swap{}, err
	}
	prog("switching repository "+t.FromRepo+" → "+t.ToRepo, 0.45)
	sw, err := sr.SwitchRepo(ctx, t.FromRepo, t.ToRepo)
	if err != nil {
		if berr := reinstallOld(ctx); berr != nil {
			err = fmt.Errorf("%w; %v", err, berr)
		}
		return Swap{}, err
	}
	prog("installing "+t.To.String(), 0.5)
	if err := pm.Install(ctx, t.ToRepo, t.To); err != nil {
		if uerr := sw.Undo(); uerr != nil {
			return Swap{}, fmt.Errorf("%w; putting %s back: %v", err, t.FromRepo, uerr)
		}
		if berr := reinstallOld(ctx); berr != nil {
			err = fmt.Errorf("%w; %v", err, berr)
		}
		return Swap{}, err
	}
	if err := putBack(true); err != nil {
		return Swap{}, fmt.Errorf("putting the configuration files back: %w", err)
	}
	back := func(ctx context.Context) error {
		if err := rm.Remove(ctx, t.Package); err != nil {
			return fmt.Errorf("removing %s: %w", t.To, err)
		}
		if err := sw.Undo(); err != nil {
			return fmt.Errorf("putting %s back: %w", t.FromRepo, err)
		}
		return reinstallOld(ctx)
	}
	done := func() {
		sw.Done()
		_ = os.RemoveAll(aside)
	}
	return Swap{Back: back, Done: done}, nil
}

// copyKeeping copies src to dst with src's mode and, as root, owner.
func copyKeeping(src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + ".dba-tmp"
	if err := os.WriteFile(tmp, b, fi.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chmod(tmp, fi.Mode().Perm()); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := chownLike(tmp, fi); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
