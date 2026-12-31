package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

type cwSys struct {
	System
	enabled []string
}

func (s *cwSys) EnableNow(_ context.Context, unit string) error {
	s.enabled = append(s.enabled, unit)
	return nil
}
func (s *cwSys) UnitStatus(context.Context, string) (bool, bool) {
	return len(s.enabled) > 0, len(s.enabled) > 0
}

// cwFake is amazon-cloudwatch-agent-ctl: fetch-config keeps the file, a refused one as .tmp.
func cwFake(t *testing.T) (CloudWatch, *[]string, *string) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc", "amazon-cloudwatch-agent.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	var ran []string
	status := `{"status": "running", "starttime": "2026-12-31T01:00:00+00:00", "configstatus": "configured", "version": "1.300075.0b2061"}`
	c := CloudWatch{Dir: dir, Source: filepath.Join(dir, "config.json"),
		Now: func() time.Time { return time.Date(2026, 12, 31, 1, 1, 0, 0, time.UTC) }}
	c.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, strings.Join(args, " "))
		if args[1] == "status" {
			return []byte(status), nil
		}
		if b, _ := os.ReadFile(c.Source); strings.Contains(string(b), "bad") {
			_ = os.WriteFile(filepath.Join(dir, "etc", "amazon-cloudwatch-agent.d", "file_config.json.tmp"), b, 0o644)
			_ = os.WriteFile(filepath.Join(dir, "etc", "amazon-cloudwatch-agent.toml"), nil, 0o644)
			return nil, &pkgmgr.CmdError{Cmd: name, Err: errors.New("exit status 1"), Output: "Under path : /metrics | Error : bad"}
		}
		return nil, os.WriteFile(filepath.Join(dir, "etc", "amazon-cloudwatch-agent.d", "file_config.json"), nil, 0o644)
	}
	return c, &ran, &status
}

func quiet(string, float64) {}

// TestCloudWatchInstall: without a configuration the package is installed and left off; a
// start asks for one, applies the operator's file once and then keeps what is applied.
func TestCloudWatchInstall(t *testing.T) {
	ctx := context.Background()
	cw, ran, _ := cwFake(t)
	pkg := &toolPkg{installed: map[string]pkgmgr.NEVRA{}, repos: map[string][]pkgmgr.NEVRA{
		"cloudwatch-agent1": {nv("amazon-cloudwatch-agent", "1.300075.0.2061")}}}
	sys, stopped := &cwSys{}, NewStopped(t.TempDir())
	mons := map[string]Monitor{"amazon-cloudwatch-agent": cw}
	ex := Exporter{Pkg: pkg, Sys: sys, Stopped: stopped, Monitors: mons, ProbeFor: time.Millisecond}
	j := api.Job{ID: "j1", Params: json.RawMessage(`{"exporter":"amazon-cloudwatch-agent"}`)}
	out, err := ex.Run(ctx, j, quiet)
	if err != nil || !strings.Contains(string(out), `"config":"none"`) || len(sys.enabled) != 0 || !stopped.Has("amazon-cloudwatch-agent") {
		t.Fatalf("install: %v %s enabled=%v", err, out, sys.enabled)
	}
	if err := ex.Postcheck(ctx, j, quiet); err != nil || len(*ran) != 0 {
		t.Fatalf("postcheck without a configuration: %v %v", err, *ran)
	}

	svc := Service{Pkg: pkg, Sys: sys, Stopped: stopped, Monitors: mons, Wait: time.Millisecond}
	start := api.Job{ID: "j2", Params: json.RawMessage(`{"program":"amazon-cloudwatch-agent","action":"start"}`)}
	if _, err := svc.Run(ctx, start, quiet); err == nil || !strings.Contains(err.Error(), "config.json") || len(sys.enabled) != 0 {
		t.Fatalf("start without a configuration: %v", err)
	}
	_ = os.WriteFile(cw.Source, []byte("bad"), 0o644)
	if _, err := svc.Run(ctx, start, quiet); err == nil || !strings.Contains(err.Error(), "Under path : /metrics") || len(sys.enabled) != 0 {
		t.Fatalf("start with a refused configuration: %v", err)
	}
	_ = os.WriteFile(cw.Source, []byte("{}"), 0o644)
	if _, err := svc.Run(ctx, start, quiet); err != nil || len(sys.enabled) != 1 {
		t.Fatalf("start: %v", err)
	}
	if err := svc.Postcheck(ctx, start, quiet); err != nil || stopped.Has("amazon-cloudwatch-agent") {
		t.Fatalf("start postcheck: %v", err)
	}
	*ran = nil
	if out, err = ex.Run(ctx, j, quiet); err != nil || !strings.Contains(string(out), `"config":"kept"`) || len(*ran) != 0 {
		t.Fatalf("again: %v %s %v", err, out, *ran)
	}
}

func TestCloudWatchHealth(t *testing.T) {
	cw, _, status := cwFake(t)
	if err := cw.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	*status = `{"status": "running", "starttime": "2026-12-31T01:00:58+00:00"}`
	if err := cw.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "just started") {
		t.Fatalf("just started: %v", err)
	}
	*status = `{"status": "stopped", "starttime": "", "configstatus": "not configured"}`
	if err := cw.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "stopped, not configured") {
		t.Fatalf("stopped: %v", err)
	}
}

// TestToolWithoutEngine: aws-cli-v2 belongs to no engine, so it installs on any host.
func TestToolWithoutEngine(t *testing.T) {
	pkg := &toolPkg{installed: map[string]pkgmgr.NEVRA{}, repos: map[string][]pkgmgr.NEVRA{
		"aws-cli2": {nv("aws-cli-v2", "2.44.9"), nv("aws-cli-v2", "2.44.10")}}}
	h := ToolUpdate{Install: true, Pkg: pkg, VersionCmd: map[string][]string{"aws-cli-v2": {"/usr/local/bin/aws", "--version"}},
		Exec: func(context.Context, string, ...string) ([]byte, error) {
			return []byte("aws-cli/2.44.10 Python/3.13.11 Linux/6.1 exe/x86_64.amzn.2023\n"), nil
		}}
	out, err := h.Run(context.Background(), toolJob(`{"tool":"aws-cli-v2"}`), quiet)
	if err != nil || !strings.Contains(string(out), "2.44.10") || len(pkg.installs) != 1 {
		t.Fatalf("%v %s %v", err, out, pkg.installs)
	}
	h.Install = false
	delete(pkg.installed, "aws-cli-v2")
	if err := h.Precheck(context.Background(), toolJob(`{"tool":"aws-cli-v2"}`), quiet); err == nil || !strings.Contains(err.Error(), "tool_install") {
		t.Fatalf("update of a missing tool: %v", err)
	}
}
