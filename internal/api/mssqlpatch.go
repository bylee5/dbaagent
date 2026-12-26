package api

import (
	"bufio"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SQL Server patches, CU and GDR (docs/mssql-patch.md): the rpmbuilder repositories
// windows/mssql<year>-patch/ hold the Microsoft installers and PATCHES.tsv, which says what
// each one is and which builds it applies to.

// MSSQL patch kinds (PATCHES.tsv kind).
const (
	PatchCU    = "CU"     // cumulative update: moves a server to the CU branch
	PatchGDR   = "GDR"    // security update of the GDR branch
	PatchCUGDR = "CU-GDR" // security update of the CU branch
)

// MSSQL branches (docs/mssql-patch.md 2).
const (
	BranchGDR = "GDR"
	BranchCU  = "CU"
)

// mssql_patch options (docs/mssql-patch.md 5.1).
const (
	PatchBackupNone   = "none"
	PatchBackupSystem = "system"
	PatchBackupAll    = "all"
	PatchRebootNotify = "notify"
	PatchRebootAuto   = "auto"
)

// MSSQLSystemDBs are what backup_before=system backs up.
var MSSQLSystemDBs = []string{"master", "model", "msdb"}

// MSSQLPatch is one row of PATCHES.tsv.
type MSSQLPatch struct {
	File        string `json:"file"`
	KB          string `json:"kb"`
	Kind        string `json:"kind"`
	Build       string `json:"build"` // ProductVersion after the patch
	Level       string `json:"level"` // CU19, GDR, CU19+GDR
	AppliesFrom string `json:"applies_from"`
	AppliesTo   string `json:"applies_to"` // inclusive
	Released    string `json:"released"`   // YYYY-MM-DD
}

// MSSQLPatchParams are the params of mssql_patch.
type MSSQLPatchParams struct {
	KB string `json:"kb"`
	// BackupBefore is none, system or all: the controller puts a backup job before the patch.
	BackupBefore string `json:"backup_before,omitempty"`
	// Reboot is notify (the default: the job ends with reboot_required) or auto.
	Reboot string `json:"reboot,omitempty"`
	// AllowBranchChange lets a CU go on a server of the GDR branch.
	AllowBranchChange bool `json:"allow_branch_change,omitempty"`
}

// MSSQLPatchResult is the result of mssql_patch.
type MSSQLPatchResult struct {
	KB             string   `json:"kb"`
	From           string   `json:"from"`
	To             string   `json:"to,omitempty"` // ProductVersion after the patch
	ExitCode       int      `json:"exit_code"`
	Summary        string   `json:"summary,omitempty"` // Summary.txt's result lines
	RebootRequired bool     `json:"reboot_required,omitempty"`
	RebootReasons  []string `json:"reboot_reasons,omitempty"`
	Rebooted       bool     `json:"rebooted,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// MSSQLPatchRequest is POST /v1/mssql/patches.
type MSSQLPatchRequest struct {
	Hostname string `json:"hostname"`
	MSSQLPatchParams
	At      string `json:"at,omitempty"` // now (default) or maintenance
	Confirm string `json:"confirm,omitempty"`
}

// MSSQLPatchPlan is the answer: checks, the patch, and the jobs once created.
type MSSQLPatchPlan struct {
	OK      bool           `json:"ok"`
	Checks  []RestoreCheck `json:"checks"`
	Role    Role           `json:"role,omitempty"`
	Confirm bool           `json:"confirm,omitempty"`
	Patch   *MSSQLPatch    `json:"patch,omitempty"`
	From    string         `json:"from,omitempty"`
	Start   *time.Time     `json:"start,omitempty"`
	Jobs    []Job          `json:"jobs,omitempty"`
}

// MSSQLPatchRepo is the repository ID of a SQL Server major (15 = 2019, 16 = 2022), "" for
// the others.
func MSSQLPatchRepo(major int) string {
	switch major {
	case 15:
		return "mssql2019-patch"
	case 16:
		return "mssql2022-patch"
	}
	return ""
}

// buildParts reads a dotted build (16.0.4175.1).
func buildParts(b string) ([]int, bool) {
	f := strings.Split(strings.TrimSpace(b), ".")
	if len(f) != 4 {
		return nil, false
	}
	out := make([]int, 4)
	for i, s := range f {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// ValidBuild reports whether b is a four-part SQL Server build.
func ValidBuild(b string) bool { _, ok := buildParts(b); return ok }

// CompareBuild compares two builds part by part; a bad build sorts first.
func CompareBuild(a, b string) int {
	pa, oka := buildParts(a)
	pb, okb := buildParts(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// BuildMajor is the first part of a build (16), 0 when bad.
func BuildMajor(b string) int {
	p, ok := buildParts(b)
	if !ok {
		return 0
	}
	return p[0]
}

// MSSQLBranch is the branch of a build: CU from the third part 4000 up, else GDR; "" when bad.
func MSSQLBranch(b string) string {
	p, ok := buildParts(b)
	if !ok {
		return ""
	}
	if p[2] >= 4000 {
		return BranchCU
	}
	return BranchGDR
}

// Branch is the branch a server is on after the patch.
func (p MSSQLPatch) Branch() string {
	if p.Kind == PatchGDR {
		return BranchGDR
	}
	return BranchCU
}

// Security reports a security update (GDR, CU-GDR).
func (p MSSQLPatch) Security() bool { return p.Kind == PatchGDR || p.Kind == PatchCUGDR }

// Fits reports whether the patch goes on a server at build: within applies_from..applies_to
// and newer than it.
func (p MSSQLPatch) Fits(build string) bool {
	return BuildMajor(build) == BuildMajor(p.Build) && CompareBuild(build, p.AppliesFrom) >= 0 &&
		CompareBuild(build, p.AppliesTo) <= 0 && CompareBuild(p.Build, build) > 0
}

// ChangesBranch reports whether the patch moves a server at build to another branch.
func (p MSSQLPatch) ChangesBranch(build string) bool { return MSSQLBranch(build) != p.Branch() }

var (
	kbRe   = regexp.MustCompile(`^KB[0-9]{6,8}$`)
	dateRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	fileRe = regexp.MustCompile(`^SQLServer(2019|2022)-KB[0-9]{6,8}-x64\.exe$`)
)

// ValidKB reports whether s is KB and digits.
func ValidKB(s string) bool { return kbRe.MatchString(s) }

// ParseMSSQLPatches reads PATCHES.tsv: tab-separated, # comments. A bad row is an error, so a
// broken file is not half used.
func ParseMSSQLPatches(text string) ([]MSSQLPatch, error) {
	var out []MSSQLPatch
	sc := bufio.NewScanner(strings.NewReader(text))
	n := 0
	seen := map[string]bool{}
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 8 {
			return nil, fmt.Errorf("PATCHES.tsv line %d: %d columns, want 8", n, len(f))
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		p := MSSQLPatch{File: f[0], KB: f[1], Kind: f[2], Build: f[3], Level: f[4], AppliesFrom: f[5], AppliesTo: f[6], Released: f[7]}
		if err := p.check(); err != nil {
			return nil, fmt.Errorf("PATCHES.tsv line %d: %w", n, err)
		}
		if seen[p.KB] {
			return nil, fmt.Errorf("PATCHES.tsv line %d: %s twice", n, p.KB)
		}
		seen[p.KB] = true
		out = append(out, p)
	}
	return out, sc.Err()
}

func (p MSSQLPatch) check() error {
	switch {
	case !fileRe.MatchString(p.File):
		return fmt.Errorf("file %q is not SQLServer<year>-KB<n>-x64.exe", p.File)
	case !ValidKB(p.KB) || !strings.Contains(p.File, "-"+p.KB+"-"):
		return fmt.Errorf("kb %q does not match the file %s", p.KB, p.File)
	case p.Kind != PatchCU && p.Kind != PatchGDR && p.Kind != PatchCUGDR:
		return fmt.Errorf("kind %q is not CU, GDR or CU-GDR", p.Kind)
	case !ValidBuild(p.Build) || !ValidBuild(p.AppliesFrom) || !ValidBuild(p.AppliesTo):
		return fmt.Errorf("builds %q %q %q are not a.b.c.d", p.Build, p.AppliesFrom, p.AppliesTo)
	case MSSQLPatchRepo(BuildMajor(p.Build)) == "" || !strings.Contains(p.File, map[int]string{15: "2019", 16: "2022"}[BuildMajor(p.Build)]):
		return fmt.Errorf("build %s is not SQL Server 2019 (15) or 2022 (16) as the file %s says", p.Build, p.File)
	case BuildMajor(p.AppliesFrom) != BuildMajor(p.Build) || BuildMajor(p.AppliesTo) != BuildMajor(p.Build):
		return fmt.Errorf("applies %s..%s is another major than %s", p.AppliesFrom, p.AppliesTo, p.Build)
	case CompareBuild(p.AppliesFrom, p.AppliesTo) > 0 || CompareBuild(p.AppliesTo, p.Build) >= 0:
		return fmt.Errorf("want applies_from <= applies_to < build: %s %s %s", p.AppliesFrom, p.AppliesTo, p.Build)
	case MSSQLBranch(p.Build) != p.Branch():
		return fmt.Errorf("build %s is on the %s branch, kind %s is not", p.Build, MSSQLBranch(p.Build), p.Kind)
	case !dateRe.MatchString(p.Released):
		return fmt.Errorf("released %q is not YYYY-MM-DD", p.Released)
	}
	return nil
}

// ApplicableMSSQLPatches are the patches that fit build, newest build first.
func ApplicableMSSQLPatches(ps []MSSQLPatch, build string) []MSSQLPatch {
	var out []MSSQLPatch
	for _, p := range ps {
		if p.Fits(build) {
			out = append(out, p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return CompareBuild(out[i].Build, out[j].Build) > 0 })
	return out
}

// BestMSSQLPatch is the patch to suggest for build: the newest of its own branch, else the
// newest; nil when none fits.
func BestMSSQLPatch(ps []MSSQLPatch, build string) *MSSQLPatch {
	fit := ApplicableMSSQLPatches(ps, build)
	for _, p := range fit {
		if !p.ChangesBranch(build) {
			return &p
		}
	}
	if len(fit) > 0 {
		return &fit[0]
	}
	return nil
}

// FindMSSQLPatch finds kb in ps.
func FindMSSQLPatch(ps []MSSQLPatch, kb string) *MSSQLPatch {
	for i := range ps {
		if strings.EqualFold(ps[i].KB, kb) {
			return &ps[i]
		}
	}
	return nil
}
