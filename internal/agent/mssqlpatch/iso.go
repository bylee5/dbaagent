package mssqlpatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// powershell runs a Windows PowerShell script with extra environment variables (paths go
// through the environment, never into the script text).
func powershell(ctx context.Context, timeout time.Duration, script string, env ...string) (string, error) {
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		return "", errors.New("this needs Windows PowerShell")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\r", "")), nil
}

var driveRE = regexp.MustCompile(`^[A-Za-z]$`)

// MountISO mounts an ISO read-only and returns its root (E:\) and how to dismount it.
func MountISO(ctx context.Context, iso string) (string, func(), error) {
	out, err := powershell(ctx, 2*time.Minute, `$ErrorActionPreference = 'Stop'
$i = Mount-DiskImage -ImagePath $env:DBA_ISO -Access ReadOnly -PassThru
$d = $null
for ($n = 0; $n -lt 30 -and -not $d; $n++) { $d = ($i | Get-Volume -ErrorAction SilentlyContinue).DriveLetter; if (-not $d) { Start-Sleep -Milliseconds 500 } }
[string]$d`, "DBA_ISO="+iso)
	dismount := func() {
		_, _ = powershell(context.Background(), time.Minute, `Dismount-DiskImage -ImagePath $env:DBA_ISO | Out-Null`, "DBA_ISO="+iso)
	}
	if err != nil {
		dismount()
		return "", nil, fmt.Errorf("Mount-DiskImage %s: %w", filepath.Base(iso), err)
	}
	lines := strings.Split(out, "\n")
	d := strings.TrimSpace(lines[len(lines)-1])
	if !driveRE.MatchString(d) {
		dismount()
		return "", nil, fmt.Errorf("mounted %s but it got no drive letter", filepath.Base(iso))
	}
	return d + `:\`, dismount, nil
}

// FileBuilds reads a file's version and product version as SQL Server builds.
func FileBuilds(ctx context.Context, path string) ([]string, error) {
	out, err := powershell(ctx, time.Minute, `$v = (Get-Item -LiteralPath $env:DBA_FILE).VersionInfo; [string]$v.FileVersion; [string]$v.ProductVersion`, "DBA_FILE="+path)
	if err != nil {
		return nil, fmt.Errorf("version of %s: %w", filepath.Base(path), err)
	}
	var builds []string
	for _, l := range strings.Split(out, "\n") {
		if b := SQLBuild(l); b != "" {
			builds = append(builds, b)
		}
	}
	return builds, nil
}
