package catalog

import (
	"fmt"
	"strconv"
	"strings"
)

// Major upgrades (docs/major-upgrade.md 2): a repository ID ends with its major, so changing
// majors is changing repositories.

// MajorPaths are the engine repositories a major upgrade may go to, one step at a time.
var MajorPaths = map[string][]string{
	"mysql84":   {"mysql97"},   // LTS → next LTS
	"mysql97":   {"mysql2610"}, // LTS → next LTS
	"mongodb83": {"mongodb90"}, // the next major only
}

// Engines are the packages whose majors follow MajorPaths; the other packages may go to any
// higher major of their family.
var majorEngines = map[string]bool{"mysql": true, "mongodb": true}

// majorMinorRepo packages are numbered like the engines (major and minor) but move with their
// engine, not by MajorPaths: percona-xtrabackup 8.4.0.8 → xtrabackup84.
var majorMinorRepo = map[string]bool{"percona-xtrabackup": true}

// MajorNumber returns the trailing number of a repository ID: mysql84 → 84, mongosh2 → 2,
// mysqlsh → -1 (no major).
func MajorNumber(repo string) int {
	f := Family(repo)
	if f == repo {
		return -1
	}
	n, err := strconv.Atoi(repo[len(f):])
	if err != nil {
		return -1
	}
	return n
}

// RepoForVersion is the repository of an installed build: engines carry major and minor
// (mysql 8.4.13 → mysql84, 26.10.0 → mysql2610, mongodb 8.3.16 → mongodb83), the rest the
// major (mongosh 2.14.0 → mongosh2, mongodb-tools 100.12 → mongodb-tools100; dba-agent 0.x and
// 1.x → dba-agent1). "" when the
// package has no numbered repository (mysql-shell is in mysqlsh).
func RepoForVersion(pkg, version string) string {
	fam := familyOf(pkg)
	if fam == "" {
		return ""
	}
	p := strings.SplitN(version, ".", 3)
	if _, err := strconv.Atoi(p[0]); err != nil {
		return ""
	}
	if pkg == AgentPackage && p[0] == "0" {
		return AgentRepo // dba-agent 0.x came from dba-agent1 too
	}
	if majorEngines[pkg] || majorMinorRepo[pkg] {
		if len(p) < 2 {
			return ""
		}
		return fam + p[0] + p[1]
	}
	return fam + p[0]
}

// familyOf is the repository family shipping pkg, "" for families without a major (mysqlsh).
func familyOf(pkg string) string {
	for fam, name := range packages {
		if name == pkg && fam != "mysqlsh" {
			return fam
		}
	}
	return ""
}

// NextMajor is the repository one major up (mongosh2 → mongosh3), the default target a
// screen offers for a tool. For engines it is the first of MajorPaths.
func NextMajor(repo string) string {
	if to := MajorPaths[repo]; len(to) > 0 {
		return to[0]
	}
	n := MajorNumber(repo)
	if n < 0 {
		return ""
	}
	return Family(repo) + strconv.Itoa(n+1)
}

// CheckMajorPath says whether pkg may move from repository from to repository to.
func CheckMajorPath(pkg, from, to string) error {
	if from == "" || to == "" {
		return fmt.Errorf("%s: the repositories are not known (%q → %q)", pkg, from, to)
	}
	if Family(from) != Family(to) || Package(to) != pkg {
		return fmt.Errorf("%s: %s is not a repository of %s", pkg, to, pkg)
	}
	if t, ok := ToolByPackage(pkg); ok && t.EngineMajor {
		return fmt.Errorf("%s: it changes majors with %s (a %s major upgrade moves it)", pkg, t.Engine, t.Engine)
	}
	if majorEngines[pkg] {
		for _, ok := range MajorPaths[from] {
			if ok == to {
				return nil
			}
		}
		allowed := MajorPaths[from]
		if len(allowed) == 0 {
			return fmt.Errorf("%s: no major upgrade from %s", pkg, from)
		}
		return fmt.Errorf("%s: %s → %s is not an upgrade path (from %s: %s)", pkg, from, to, from, strings.Join(allowed, ", "))
	}
	if MajorNumber(to) <= MajorNumber(from) || MajorNumber(from) < 0 {
		return fmt.Errorf("%s: %s is not a higher major than %s", pkg, to, from)
	}
	return nil
}

// RepoOfInstalled is the repository an installed build came from: its major's (mongosh 3.x →
// mongosh3 after a major upgrade), or def when the version names none of def's family.
func RepoOfInstalled(pkg, version, def string) string {
	if r := RepoForVersion(pkg, version); r != "" && Family(r) == Family(def) {
		return r
	}
	return def
}

// MajorPackage reports whether pkg is installed from repositories numbered by major, so a
// major upgrade can apply.
func MajorPackage(pkg string) bool {
	if t, ok := ToolByPackage(pkg); ok && t.EngineMajor {
		return false // it moves with its engine's major upgrade (percona-xtrabackup with mysql)
	}
	return familyOf(pkg) != "" && !windowsPackage(pkg)
}

// windowsPackage: the Windows packages (docs/windows-mssql.md 4.1) have no major upgrade; a
// new major is a new rpmbuilder repository the operator installs by hand.
func windowsPackage(pkg string) bool {
	for _, e := range Exporters {
		if e.Package == pkg && e.OS == "windows" {
			return true
		}
	}
	for _, t := range Tools {
		if t.Package == pkg && t.OS == "windows" {
			return true
		}
	}
	return false
}
