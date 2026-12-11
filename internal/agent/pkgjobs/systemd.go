package pkgjobs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

// System is the service manager the agent runs under.
type System interface {
	// Available reports whether the agent runs as a systemd service.
	Available() error
	// Launch runs argv as a transient unit outside the agent's cgroup, so it survives an
	// agent restart and its output does not go to a pipe the old agent holds.
	Launch(ctx context.Context, unit, description string, argv []string) error
	// UnitState reports whether unit is still running, and whether it failed. A transient unit
	// that finished successfully is unloaded and reads as not running, not failed.
	UnitState(ctx context.Context, unit string) (running, failed bool, err error)
	// UnitLog returns the last lines unit logged, and clears a failed unit.
	UnitLog(ctx context.Context, unit string) string
	// RestartAgent asks systemd to restart dba-agent without waiting for it.
	RestartAgent(ctx context.Context) error
	// EnableNow enables and starts a unit (e.g. node_exporter.service).
	EnableNow(ctx context.Context, unit string) error
	// DisableNow stops and disables a unit, so it stays stopped after a reboot.
	DisableNow(ctx context.Context, unit string) error
	// UnitStatus reports whether a unit is active and enabled.
	UnitStatus(ctx context.Context, unit string) (active, enabled bool)
	// Control runs systemctl start, stop or restart on a unit and waits for it.
	Control(ctx context.Context, action, unit string) error
}

// Systemd is System on a systemd host.
type Systemd struct{ Service string }

func (s Systemd) Available() error {
	if os.Getenv("INVOCATION_ID") == "" {
		return errors.New("the agent is not running as a systemd service (INVOCATION_ID is not set)")
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return err
	}
	return nil
}

func (Systemd) Launch(ctx context.Context, unit, description string, argv []string) error {
	args := append([]string{"--unit=" + unit, "--description=" + description, "--quiet",
		"--setenv=LC_ALL=C", "--"}, argv...)
	out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput()
	if err != nil {
		return errors.New("systemd-run: " + strings.TrimSpace(string(out)) + ": " + err.Error())
	}
	return nil
}

func (Systemd) UnitState(ctx context.Context, unit string) (bool, bool, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "ActiveState", "--value", unit+".service").Output()
	if err != nil {
		return false, false, err
	}
	switch strings.TrimSpace(string(out)) {
	case "active", "activating", "deactivating", "reloading":
		return true, false, nil
	case "failed":
		return false, true, nil
	}
	return false, false, nil
}

func (Systemd) UnitLog(ctx context.Context, unit string) string {
	out, _ := exec.CommandContext(ctx, "journalctl", "-u", unit+".service", "-n", "20", "--no-pager", "-o", "cat").Output()
	_ = exec.CommandContext(ctx, "systemctl", "reset-failed", unit+".service").Run()
	return strings.TrimSpace(string(out))
}

func (s Systemd) RestartAgent(ctx context.Context) error {
	return exec.CommandContext(ctx, "systemctl", "--no-block", "restart", s.Service).Run()
}

func (Systemd) EnableNow(ctx context.Context, unit string) error {
	out, err := exec.CommandContext(ctx, "systemctl", "enable", "--now", unit).CombinedOutput()
	if err != nil {
		return errors.New("systemctl enable --now " + unit + ": " + strings.TrimSpace(string(out)))
	}
	return nil
}

func (Systemd) DisableNow(ctx context.Context, unit string) error {
	out, err := exec.CommandContext(ctx, "systemctl", "disable", "--now", unit).CombinedOutput()
	if err != nil {
		return errors.New("systemctl disable --now " + unit + ": " + strings.TrimSpace(string(out)))
	}
	return nil
}

func (Systemd) UnitStatus(ctx context.Context, unit string) (bool, bool) {
	a := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", unit).Run() == nil
	e := exec.CommandContext(ctx, "systemctl", "is-enabled", "--quiet", unit).Run() == nil
	return a, e
}

func (Systemd) Control(ctx context.Context, action, unit string) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return errors.New("unsupported systemctl action " + action)
	}
	out, err := exec.CommandContext(ctx, "systemctl", action, unit).CombinedOutput()
	if err != nil {
		return errors.New("systemctl " + action + " " + unit + ": " + strings.TrimSpace(string(out)))
	}
	return nil
}
