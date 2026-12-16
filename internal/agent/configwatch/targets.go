package configwatch

import (
	"context"
	"io/fs"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
)

// Catalog resolves the files to watch besides the engines' (docs/conf-backup-redesign.md 3): the
// catalog files of the installed packages and the policy's extra paths, globs expanded. A file
// the policy does not allow (outside /etc/, a secret) is left out with a warning.
type Catalog struct {
	Installed func(ctx context.Context, pkg string) bool
	Policy    func() api.ConfPolicy // nil: no extra paths
	Log       *slog.Logger
	// Root prefixes every path (tests); "" in production.
	Root string
}

// Targets implements Watcher.Targets.
func (c Catalog) Targets(ctx context.Context) []File {
	var pol api.ConfPolicy
	if c.Policy != nil {
		pol = c.Policy()
	}
	var out []File
	installed := map[string]bool{}
	for _, cf := range catalog.ConfFiles {
		if cf.Engine != "" { // the agent watches the engines' files at their configured paths
			continue
		}
		ok, asked := installed[cf.Package]
		if !asked {
			ok = c.Installed != nil && c.Installed(ctx, cf.Package)
			installed[cf.Package] = ok
		}
		if !ok {
			continue
		}
		secrets := append(append([]string{}, cf.SecretsOf()...), pol.ExtraKeys...)
		for _, p := range c.expand(cf.Package, cf.Path) {
			out = append(out, File{Package: cf.Package, Path: p, Format: cf.Format, Secrets: secrets})
		}
	}
	secrets := append(append([]string{}, catalog.DefaultSecrets...), pol.ExtraKeys...)
	for _, x := range pol.ExtraPaths {
		if why := configfile.Forbidden(x); why != "" {
			c.Log.Warn("conf backup extra path refused", "path", x, "reason", why)
			continue
		}
		for _, p := range c.expand(catalog.ExtraPackage, x) {
			out = append(out, File{Package: catalog.ExtraPackage, Path: p, Format: catalog.ConfFormat(p), Secrets: secrets})
		}
	}
	return out
}

// expand lists the files a path or glob names (a ** element matches any number of directories),
// at most catalog.ConfMaxFiles, refused paths and symlinks left out. A plain path is returned as
// it is, so a file that disappears is reported deleted.
func (c Catalog) expand(pkg, pattern string) []string {
	if !strings.ContainsAny(pattern, "*?[") {
		return []string{c.Root + pattern}
	}
	base := pattern
	for strings.ContainsAny(base, "*?[") {
		base = path.Dir(base)
	}
	var found []string
	_ = filepath.WalkDir(c.Root+base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, c.Root))
		if match(strings.Split(pattern, "/"), strings.Split(rel, "/")) && configfile.Forbidden(rel) == "" {
			found = append(found, rel)
		}
		return nil
	})
	sort.Strings(found)
	if len(found) > catalog.ConfMaxFiles {
		c.Log.Warn("too many conf files; the rest are not copied", "package", pkg, "glob", pattern, "found", len(found), "max", catalog.ConfMaxFiles)
		found = found[:catalog.ConfMaxFiles]
	}
	for i := range found {
		found[i] = c.Root + found[i]
	}
	return found
}

// match reports whether the path elements match the pattern elements; "**" matches zero or more.
func match(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(name); i++ {
				if match(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], name[0]); !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}
