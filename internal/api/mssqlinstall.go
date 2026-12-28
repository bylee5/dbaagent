package api

import (
	"fmt"
	"regexp"
	"strings"
)

// SQL Server installation (docs/mssql-install.md): the rpmbuilder repositories
// windows/mssql2019/ and windows/mssql2022/ hold the install media,
// mssql-<year>-<build>-<edition>-x64.iso, with SHA256SUMS and LATEST.

// MSSQL editions of the install media.
const (
	EditionStandard  = "standard"
	EditionDeveloper = "developer"
)

// mssql_install patch choices (docs/mssql-install.md 4.1).
const (
	InstallPatchCU   = "cu"
	InstallPatchGDR  = "gdr"
	InstallPatchNone = "none"
)

// MSSQL install defaults (docs/mssql-install.md 3).
const (
	DefaultMSSQLRoot      = `D:\MSSQL`
	DefaultMSSQLPort      = 1433
	DefaultMSSQLCollation = "Korean_Wansung_CI_AS"
	DefaultMSSQLMajor     = 2022
)

// MSSQLInstallParams are the params of mssql_install.
type MSSQLInstallParams struct {
	Major       int    `json:"major,omitempty"` // 2019 or 2022
	Build       string `json:"build,omitempty"` // the media build, default LATEST
	Edition     string `json:"edition"`
	Instance    string `json:"instance,omitempty"`
	Root        string `json:"root,omitempty"`
	Port        int    `json:"port,omitempty"`
	Collation   string `json:"collation,omitempty"`
	MaxMemoryMB int    `json:"max_memory_mb,omitempty"`
	Patch       string `json:"patch,omitempty"` // cu (default), gdr or none
	PatchKB     string `json:"patch_kb,omitempty"`
	Firewall    bool   `json:"firewall,omitempty"`
}

// MSSQLInstallResult is the result of mssql_install.
type MSSQLInstallResult struct {
	Instance       string   `json:"instance"`
	Media          string   `json:"media"` // the ISO
	MediaBuild     string   `json:"media_build"`
	PatchKB        string   `json:"patch_kb,omitempty"`
	Version        string   `json:"version,omitempty"` // ProductVersion after the install
	Edition        string   `json:"edition,omitempty"`
	Port           int      `json:"port,omitempty"`
	ExitCode       int      `json:"exit_code"`
	Summary        string   `json:"summary,omitempty"`
	Login          string   `json:"login,omitempty"` // dba_agent
	SecretVersion  int      `json:"secret_version,omitempty"`
	SADisabled     bool     `json:"sa_disabled,omitempty"`
	RebootRequired bool     `json:"reboot_required,omitempty"`
	RebootReasons  []string `json:"reboot_reasons,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// MSSQLInstallRequest is POST /v1/mssql/installs.
type MSSQLInstallRequest struct {
	Hostname string `json:"hostname"`
	MSSQLInstallParams
	Confirm string `json:"confirm,omitempty"`
}

// MSSQLInstallPlan is the answer: checks, and the job once created.
type MSSQLInstallPlan struct {
	OK      bool               `json:"ok"`
	Checks  []RestoreCheck     `json:"checks"`
	Role    Role               `json:"role,omitempty"`
	Confirm bool               `json:"confirm,omitempty"`
	Params  MSSQLInstallParams `json:"params"`
	Job     *Job               `json:"job,omitempty"`
}

// MSSQLMediaRepo is the repository of a major's install media ("" when not 2019 or 2022).
func MSSQLMediaRepo(year int) string {
	switch year {
	case 2019, 2022:
		return fmt.Sprintf("mssql%d", year)
	}
	return ""
}

// MSSQLYear is the product year of a major version (15 = 2019, 16 = 2022), 0 when unknown.
func MSSQLYear(major int) int {
	switch major {
	case 15:
		return 2019
	case 16:
		return 2022
	}
	return 0
}

// MSSQLMajorOf is the major version of a product year (2019 = 15), 0 when unknown.
func MSSQLMajorOf(year int) int {
	switch year {
	case 2019:
		return 15
	case 2022:
		return 16
	}
	return 0
}

// MSSQLMediaName is the ISO of a build and edition.
func MSSQLMediaName(year int, build, edition string) string {
	return fmt.Sprintf("mssql-%d-%s-%s-x64.iso", year, build, edition)
}

var mediaRE = regexp.MustCompile(`^mssql-(2019|2022)-(\d+\.\d+\.\d+\.\d+)-(standard|developer)-x64\.iso$`)

// ParseMSSQLMedia reads an ISO name: year, build, edition.
func ParseMSSQLMedia(name string) (year int, build, edition string, ok bool) {
	m := mediaRE.FindStringSubmatch(name)
	if m == nil {
		return 0, "", "", false
	}
	fmt.Sscan(m[1], &year)
	if BuildMajor(m[2]) != MSSQLMajorOf(year) {
		return 0, "", "", false
	}
	return year, m[2], m[3], true
}

var instanceRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,15}$`)

// Normalize fills the defaults and checks the params (docs/mssql-install.md 4.1).
func (p *MSSQLInstallParams) Normalize() error {
	if p.Major == 0 {
		p.Major = DefaultMSSQLMajor
	}
	if MSSQLMediaRepo(p.Major) == "" {
		return fmt.Errorf("major %d: 2019 or 2022", p.Major)
	}
	if p.Build != "" && (!ValidBuild(p.Build) || BuildMajor(p.Build) != MSSQLMajorOf(p.Major)) {
		return fmt.Errorf("build %q is not a SQL Server %d build (%d.0.x.y)", p.Build, p.Major, MSSQLMajorOf(p.Major))
	}
	p.Edition = strings.ToLower(p.Edition)
	if p.Edition != EditionStandard && p.Edition != EditionDeveloper {
		return fmt.Errorf("edition %q: standard or developer", p.Edition)
	}
	if p.Instance == "" {
		p.Instance = "MSSQLSERVER"
	}
	if !instanceRE.MatchString(p.Instance) || strings.EqualFold(p.Instance, "DEFAULT") {
		return fmt.Errorf("instance %q: a letter, then up to 15 letters, digits or _", p.Instance)
	}
	if strings.EqualFold(p.Instance, "MSSQLSERVER") {
		p.Instance = "MSSQLSERVER"
	}
	if p.Root == "" {
		p.Root = DefaultMSSQLRoot
	}
	p.Root = strings.TrimRight(p.Root, `\`)
	if !regexp.MustCompile(`^[A-Za-z]:\\[^"<>|?*;=]+$`).MatchString(p.Root) {
		return fmt.Errorf("root %q: an absolute folder such as D:\\MSSQL", p.Root)
	}
	if p.Port == 0 {
		p.Port = DefaultMSSQLPort
	}
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("port %d", p.Port)
	}
	if p.Collation == "" {
		p.Collation = DefaultMSSQLCollation
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_]{3,64}$`).MatchString(p.Collation) {
		return fmt.Errorf("collation %q", p.Collation)
	}
	if p.MaxMemoryMB != 0 && p.MaxMemoryMB < 1024 {
		return fmt.Errorf("max_memory_mb %d: at least 1024", p.MaxMemoryMB)
	}
	if p.Patch == "" {
		p.Patch = InstallPatchCU
	}
	switch p.Patch {
	case InstallPatchCU, InstallPatchGDR, InstallPatchNone:
	default:
		return fmt.Errorf("patch %q: cu, gdr or none", p.Patch)
	}
	if p.PatchKB != "" && (!ValidKB(p.PatchKB) || p.Patch == InstallPatchNone) {
		return fmt.Errorf("patch_kb %q: a KB number, with patch cu or gdr", p.PatchKB)
	}
	return nil
}

// InstallPatch picks the patch to slipstream onto a media build (docs/mssql-install.md 1):
// the newest of the branch that applies to the build, or kb; nil when none.
func InstallPatch(all []MSSQLPatch, build, branch, kb string) (*MSSQLPatch, error) {
	kinds := map[string]bool{PatchCU: true, PatchCUGDR: true}
	if branch == InstallPatchGDR {
		kinds = map[string]bool{PatchGDR: true}
	}
	var best *MSSQLPatch
	for i := range all {
		p := all[i]
		if !kinds[p.Kind] || !p.Fits(build) || CompareBuild(p.Build, build) <= 0 {
			continue
		}
		if kb != "" {
			if p.KB == kb {
				return &p, nil
			}
			continue
		}
		if best == nil || CompareBuild(p.Build, best.Build) > 0 {
			best = &p
		}
	}
	if kb != "" {
		return nil, fmt.Errorf("%s is not a %s-branch patch for build %s in PATCHES.tsv", kb, strings.ToUpper(branch), build)
	}
	return best, nil
}
