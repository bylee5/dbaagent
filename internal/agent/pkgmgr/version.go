// Package pkgmgr installs and queries packages from the rpmbuilder yum repositories (DESIGN 6.1).
package pkgmgr

import (
	"fmt"
	"strconv"
	"strings"
)

// NEVRA identifies one package build. Versions are always pinned to a full NEVRA.
type NEVRA struct {
	Name    string `json:"name"`
	Epoch   string `json:"epoch,omitempty"`
	Version string `json:"version"`
	Release string `json:"release"`
	Arch    string `json:"arch,omitempty"`
}

// EVR is epoch:version-release (epoch omitted when 0; release omitted when empty, as for
// the Windows packages, docs/windows-mssql.md 4.1).
func (n NEVRA) EVR() string {
	v := n.Version
	if n.Release != "" {
		v += "-" + n.Release
	}
	if n.Epoch == "" || n.Epoch == "0" {
		return v
	}
	return n.Epoch + ":" + v
}

// String is the dnf package spec name-[epoch:]version-release[.arch].
func (n NEVRA) String() string {
	s := n.Name + "-" + n.EVR()
	if n.Arch != "" {
		s += "." + n.Arch
	}
	return s
}

// SameBuild reports whether a and b are the same package build (arch is ignored when unset).
func (n NEVRA) SameBuild(o NEVRA) bool {
	return n.Name == o.Name && CompareEVR(n, o) == 0 && (n.Arch == "" || o.Arch == "" || n.Arch == o.Arch)
}

// parseQF parses "name|epoch|version|release|arch" lines printed by rpm/dnf --qf.
func parseQF(line string) (NEVRA, error) {
	f := strings.Split(strings.TrimSpace(line), "|")
	if len(f) != 5 || f[0] == "" || f[2] == "" {
		return NEVRA{}, fmt.Errorf("unexpected package line %q", line)
	}
	e := f[1]
	if e == "(none)" {
		e = "0"
	}
	return NEVRA{Name: f[0], Epoch: e, Version: f[2], Release: f[3], Arch: f[4]}, nil
}

// MatchVersion reports whether n matches a requested version: "1.2.3", "1.2.3-1.DBA" or
// "2:1.2.3-1.DBA". The epoch is only compared when given.
func (n NEVRA) MatchVersion(want string) bool {
	if want == "" {
		return false
	}
	if i := strings.IndexByte(want, ':'); i >= 0 {
		if epochNum(want[:i]) != epochNum(n.Epoch) {
			return false
		}
		want = want[i+1:]
	}
	if strings.Contains(want, "-") {
		return want == n.Version+"-"+n.Release
	}
	return want == n.Version
}

// CompareEVR orders two builds of the same package like rpm does.
func CompareEVR(a, b NEVRA) int {
	if c := cmpInt(epochNum(a.Epoch), epochNum(b.Epoch)); c != 0 {
		return c
	}
	if c := Vercmp(a.Version, b.Version); c != 0 {
		return c
	}
	return Vercmp(a.Release, b.Release)
}

func epochNum(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isAlnum(c byte) bool { return isDigit(c) || isAlpha(c) }

// Vercmp compares version or release strings with rpm's rpmvercmp rules, including
// ~ (sorts before anything) and ^ (sorts after the base but before a longer version).
func Vercmp(a, b string) int {
	if a == b {
		return 0
	}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for i < len(a) && !isAlnum(a[i]) && a[i] != '~' && a[i] != '^' {
			i++
		}
		for j < len(b) && !isAlnum(b[j]) && b[j] != '~' && b[j] != '^' {
			j++
		}
		if i < len(a) && a[i] == '~' || j < len(b) && b[j] == '~' {
			if i >= len(a) || a[i] != '~' {
				return 1
			}
			if j >= len(b) || b[j] != '~' {
				return -1
			}
			i, j = i+1, j+1
			continue
		}
		if i < len(a) && a[i] == '^' || j < len(b) && b[j] == '^' {
			if i >= len(a) {
				return -1
			}
			if j >= len(b) {
				return 1
			}
			if a[i] != '^' {
				return 1
			}
			if b[j] != '^' {
				return -1
			}
			i, j = i+1, j+1
			continue
		}
		if i >= len(a) || j >= len(b) {
			break
		}
		si, sj := i, j
		num := isDigit(a[i])
		if num {
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
		} else {
			for i < len(a) && isAlpha(a[i]) {
				i++
			}
			for j < len(b) && isAlpha(b[j]) {
				j++
			}
		}
		s1, s2 := a[si:i], b[sj:j]
		if s2 == "" { // segments of different types: numeric is newer
			if num {
				return 1
			}
			return -1
		}
		if num {
			s1, s2 = strings.TrimLeft(s1, "0"), strings.TrimLeft(s2, "0")
			if c := cmpInt(len(s1), len(s2)); c != 0 {
				return c
			}
		}
		if c := strings.Compare(s1, s2); c != 0 {
			return c
		}
	}
	switch {
	case i >= len(a) && j >= len(b):
		return 0
	case i >= len(a):
		return -1
	}
	return 1
}
