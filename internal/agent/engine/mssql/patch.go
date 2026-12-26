package mssql

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/mssqlpatch"
	"github.com/bylee5/dbaagent/internal/api"
)

// Patch is the mssql_patch job (docs/mssql-patch.md 4.3): a CU or GDR from the repository on
// the adopted instance, with Microsoft's installer. It does not undo a failed patch (6).
type Patch struct {
	*Engine
	Repo mssqlpatch.Repo
	// Dir is where installers are downloaded (<state>\patch).
	Dir string
	// Services checks and starts SQL Server Agent; nil: not checked.
	Services ServiceControl

	// The rest are Windows by default and fakes in tests.
	Verify        mssqlpatch.Verifier
	Exec          func(ctx context.Context, exe string, args ...string) (code int, err error)
	Pending       func() (bool, []string)
	InstallerBusy func() bool
	Free          func(path string) (uint64, error)
	Restart       func(ctx context.Context, reason string) error
	Summary       func(major int) string // Summary.txt of the installer
	// Connect bounds the wait for SQL Server after the installer (default 30m: the upgrade
	// scripts refuse logins with 18401 meanwhile); Poll is the retry interval (default 10s).
	Connect, Poll time.Duration
	// Timeout bounds the installer (default 2h).
	Timeout time.Duration
	// Inspect reads the instance's properties and databases (default: over a connection).
	Inspect func(ctx context.Context) (ServerInfo, []api.InstanceDB, error)
}

func (h Patch) inspect(ctx context.Context) (ServerInfo, []api.InstanceDB, error) {
	if h.Inspect != nil {
		return h.Inspect(ctx)
	}
	db, err := h.Open(ctx, "master")
	if err != nil {
		return ServerInfo{}, nil, err
	}
	defer db.Close()
	info, err := Info(ctx, db)
	if err != nil {
		return info, nil, err
	}
	dbs, err := Databases(ctx, db)
	return info, dbs, err
}

// patchState is the checkpoint across the automatic restart.
type patchState struct {
	Result  api.MSSQLPatchResult `json:"result"`
	Build   string               `json:"build"`
	Online  []string             `json:"online"`
	AgentOn bool                 `json:"agent_on"`
}

func (h Patch) pending() (bool, []string) {
	if h.Pending != nil {
		return h.Pending()
	}
	return mssqlpatch.RebootPending()
}

func (h Patch) busy() bool {
	if h.InstallerBusy != nil {
		return h.InstallerBusy()
	}
	return mssqlpatch.InstallerBusy()
}

func (h Patch) free(path string) (uint64, error) {
	if h.Free != nil {
		return h.Free(path)
	}
	return mssqlpatch.FreeBytes(path)
}

func (h Patch) exec(ctx context.Context, exe string, args ...string) (int, error) {
	if h.Exec != nil {
		return h.Exec(ctx, exe, args...)
	}
	err := exec.CommandContext(ctx, exe, args...).Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

func (h Patch) restart(ctx context.Context, reason string) error {
	if h.Restart != nil {
		return h.Restart(ctx, reason)
	}
	return exec.CommandContext(ctx, "shutdown.exe", "/r", "/t", "60", "/c", reason).Run()
}

func (h Patch) summaryFile(major int) string {
	if h.Summary != nil {
		return h.Summary(major)
	}
	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		pf = `C:\Program Files`
	}
	return filepath.Join(pf, "Microsoft SQL Server", fmt.Sprint(major*10), "Setup Bootstrap", "Log", "Summary.txt")
}

func dur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func parsePatch(j api.Job) (api.MSSQLPatchParams, error) {
	var p api.MSSQLPatchParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if !api.ValidKB(p.KB) {
		return p, fmt.Errorf("kb %q is not KB<number>", p.KB)
	}
	switch p.Reboot {
	case "", api.PatchRebootNotify, api.PatchRebootAuto:
	default:
		return p, fmt.Errorf("reboot %q is not notify or auto", p.Reboot)
	}
	return p, nil
}

// target finds the patch and checks it against the instance (docs/mssql-patch.md 4.3).
func (h Patch) target(ctx context.Context, p api.MSSQLPatchParams) (Found, ServerInfo, api.MSSQLPatch, error) {
	if !h.Managed() {
		return Found{}, ServerInfo{}, api.MSSQLPatch{}, errors.New("SQL Server is not adopted by the agent (mssql_adopt first)")
	}
	f, err := h.Pick()
	if err != nil {
		return f, ServerInfo{}, api.MSSQLPatch{}, err
	}
	info, _, err := h.inspect(ctx)
	if err != nil {
		return f, info, api.MSSQLPatch{}, err
	}
	all, err := h.Repo.List(ctx, info.Major)
	if err != nil {
		return f, info, api.MSSQLPatch{}, err
	}
	pt := api.FindMSSQLPatch(all, p.KB)
	switch {
	case pt == nil:
		return f, info, api.MSSQLPatch{}, fmt.Errorf("%s is not in windows/%s/PATCHES.tsv", p.KB, api.MSSQLPatchRepo(info.Major))
	case api.BuildMajor(pt.Build) != info.Major:
		return f, info, *pt, fmt.Errorf("%s is for SQL Server major %d, this instance is %d", p.KB, api.BuildMajor(pt.Build), info.Major)
	case api.CompareBuild(pt.Build, info.Version) <= 0:
		return f, info, *pt, fmt.Errorf("the instance is at %s, %s brings %s: nothing newer", info.Version, p.KB, pt.Build)
	case !pt.Fits(info.Version):
		return f, info, *pt, fmt.Errorf("%s applies to builds %s to %s, the instance is at %s", p.KB, pt.AppliesFrom, pt.AppliesTo, info.Version)
	case pt.ChangesBranch(info.Version) && !p.AllowBranchChange:
		return f, info, *pt, fmt.Errorf("%s moves the instance from the %s branch to %s, which cannot be undone: allow_branch_change is needed", p.KB, api.MSSQLBranch(info.Version), pt.Branch())
	}
	return f, info, *pt, nil
}

func (h Patch) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := parsePatch(j)
	if err != nil {
		return err
	}
	_, info, pt, err := h.target(ctx, p)
	if err != nil {
		return err
	}
	if on, why := h.pending(); on {
		return fmt.Errorf("Windows waits for a restart (%s): restart the server first", strings.Join(why, ", "))
	}
	if h.busy() {
		return errors.New("another installer is running (Windows Installer holds Global\\_MSIExecute)")
	}
	size, err := h.Repo.Size(ctx, info.Major, pt)
	if err != nil {
		return err
	}
	need := uint64(size)*3 + 2<<30
	drives := []string{h.Dir}
	if sd := os.Getenv("SystemDrive"); sd != "" {
		drives = append(drives, sd+`\`)
	}
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return err
	}
	for _, d := range drives {
		free, err := h.free(d)
		if err != nil {
			return fmt.Errorf("free space on %s: %w", d, err)
		}
		if free < need {
			return fmt.Errorf("%s has %d MB free, the patch needs %d MB (3 x %d MB + 2 GB)", d, free>>20, need>>20, size>>20)
		}
	}
	prog(fmt.Sprintf("%s %s (%s) on %s %s", pt.KB, pt.Build, pt.Level, info.Instance, info.Version), 0.05)
	return nil
}

func (h Patch) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := parsePatch(j)
	if err != nil {
		return nil, err
	}
	if h.Lock != nil { // no backup or restore meanwhile
		h.Lock.Lock()
		defer h.Lock.Unlock()
	}
	f, info, pt, err := h.target(ctx, p)
	if err != nil {
		return nil, err
	}
	st := patchState{Result: api.MSSQLPatchResult{KB: pt.KB, From: info.Version}, Build: pt.Build}
	if _, dbs, err := h.inspect(ctx); err == nil {
		for _, d := range dbs {
			if d.State == "ONLINE" {
				st.Online = append(st.Online, d.Name)
			}
		}
	}
	agent := agentService(f.Service)
	if h.Services != nil && agent != "" {
		st.AgentOn, _ = h.Services.UnitStatus(ctx, agent)
	}

	prog("downloading "+pt.File, 0.1)
	file, err := h.Repo.Download(ctx, info.Major, pt, h.Dir, h.Verify)
	if err != nil {
		return nil, err
	}
	defer mssqlpatch.Remove(h.Dir, pt.KB)

	prog(fmt.Sprintf("running %s /Action=Patch /InstanceName=%s (SQL Server stops meanwhile)", pt.File, f.Name), 0.3)
	ictx, cancel := context.WithTimeout(ctx, dur(h.Timeout, 2*time.Hour))
	code, err := h.exec(ictx, file, "/quiet", "/IAcceptSQLServerLicenseTerms", "/Action=Patch", "/InstanceName="+f.Name)
	cancel()
	st.Result.ExitCode = code
	st.Result.Summary = readSummary(h.summaryFile(info.Major))
	if err != nil {
		raw, _ := json.Marshal(st.Result)
		return raw, fmt.Errorf("running the installer: %w", err)
	}
	if code != 0 && code != 3010 {
		raw, _ := json.Marshal(st.Result)
		return raw, fmt.Errorf("the installer ended with exit code %d: %s", code, oneLine(st.Result.Summary))
	}
	prog(fmt.Sprintf("installer exit code %d; waiting for SQL Server", code), 0.7)
	if err := h.verify(ctx, &st, prog); err != nil {
		raw, _ := json.Marshal(st.Result)
		return raw, err
	}
	pend, why := h.pending()
	st.Result.RebootRequired = code == 3010 || pend
	st.Result.RebootReasons = why
	if code == 3010 && !pend {
		st.Result.RebootReasons = append(st.Result.RebootReasons, "installer exit code 3010")
	}
	if st.Result.RebootRequired && p.Reboot == api.PatchRebootAuto {
		if err := jobrunner.Checkpoint(ctx, st); err != nil {
			raw, _ := json.Marshal(st.Result)
			return raw, fmt.Errorf("saving the job before the restart: %w", err)
		}
		prog("restarting Windows in 60s to finish "+pt.KB, 0.9)
		if err := h.restart(ctx, "dba-agent mssql_patch "+pt.KB); err != nil {
			raw, _ := json.Marshal(st.Result)
			return raw, fmt.Errorf("shutdown /r: %w (the patch is on, the restart is still needed)", err)
		}
		return nil, jobrunner.ErrHandoff
	}
	return json.Marshal(st.Result)
}

// Resume runs after the automatic restart: the same checks again.
func (h Patch) Resume(ctx context.Context, _ api.Job, raw json.RawMessage, prog jobrunner.Progress) (json.RawMessage, error) {
	var st patchState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	st.Result.Rebooted = true
	prog("Windows restarted; checking SQL Server", 0.92)
	if err := h.verify(ctx, &st, prog); err != nil {
		b, _ := json.Marshal(st.Result)
		return b, err
	}
	st.Result.RebootRequired, st.Result.RebootReasons = h.pending()
	return json.Marshal(st.Result)
}

// verify waits for SQL Server to take logins again and checks the build, the databases that
// were ONLINE and SQL Server Agent (docs/mssql-patch.md 4.3 POSTCHECK).
func (h Patch) verify(ctx context.Context, st *patchState, prog jobrunner.Progress) error {
	deadline := time.Now().Add(dur(h.Connect, 30*time.Minute))
	var info ServerInfo
	var dbs []api.InstanceDB
	for {
		var err error
		if info, dbs, err = h.inspect(ctx); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("SQL Server did not take logins within %s after the installer: %w", dur(h.Connect, 30*time.Minute), err)
		}
		prog("waiting for SQL Server: "+oneLine(err.Error()), 0.75)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dur(h.Poll, 10*time.Second)):
		}
	}
	st.Result.To = info.Version
	if info.Version != st.Build {
		return fmt.Errorf("SQL Server is at %s after the installer, %s brings %s", info.Version, st.Result.KB, st.Build)
	}
	state := map[string]string{}
	for _, d := range dbs {
		state[d.Name] = d.State
	}
	var off []string
	for _, n := range st.Online {
		if state[n] != "ONLINE" {
			off = append(off, n+" "+orStr(state[n], "missing"))
		}
	}
	if len(off) > 0 {
		return fmt.Errorf("databases ONLINE before the patch are not now: %s", strings.Join(off, ", "))
	}
	if st.AgentOn && h.Services != nil {
		f, err := h.Pick()
		if agent := agentService(f.Service); err == nil && agent != "" {
			if on, _ := h.Services.UnitStatus(ctx, agent); !on {
				if err := h.Services.Control(ctx, "start", agent); err != nil {
					st.Result.Warnings = append(st.Result.Warnings, fmt.Sprintf("%s ran before the patch and did not start again: %v", agent, err))
				}
			}
		}
	}
	prog(fmt.Sprintf("SQL Server %s, %d databases online", info.Version, len(st.Online)), 0.85)
	return nil
}

func (h Patch) Postcheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := parsePatch(j)
	if err != nil {
		return err
	}
	info, _, err := h.inspect(ctx)
	if err != nil {
		return err
	}
	all, err := h.Repo.List(ctx, info.Major)
	if err != nil {
		return err
	}
	if pt := api.FindMSSQLPatch(all, p.KB); pt != nil && info.Version != pt.Build {
		return fmt.Errorf("SQL Server is at %s, %s brings %s", info.Version, p.KB, pt.Build)
	}
	return nil
}

// readSummary keeps the result lines of the installer's Summary.txt.
func readSummary(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() && len(out) < 8 {
		l := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		for _, k := range []string{"Final result:", "Exit code (Decimal):", "Exit message:", "Exit facility code:", "Requested action:"} {
			if strings.HasPrefix(l, k) {
				out = append(out, strings.Join(strings.Fields(l), " "))
			}
		}
	}
	return strings.Join(out, "; ")
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
