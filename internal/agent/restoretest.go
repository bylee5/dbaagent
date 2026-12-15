package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// restoreTest runs restore_test jobs (DESIGN 8): a backup of another host is restored onto
// this host, a test server, checked like any restore and timed against the RTO target.
//
// The test server is reused every week, so its data must be replaceable without asking, but
// a restore_test must never wipe a server that holds anything else. The first run on a host
// is a new-host restore, which refuses a server with application schemas; after a success a
// state file marks the data as restore_test's own, and later runs replace it in place. The
// replaced directories are deleted at once: on a test server nobody needs them.
type restoreTest struct {
	restore  jobrunner.Handler // the restore handlers, by engine
	host     string
	stateDir string
	done     func(engine, source string, took, target time.Duration, finished time.Time)
	log      *slog.Logger
	now      func() time.Time
}

// restoreTestState is the state file of the last successful restore_test of an engine.
type restoreTestState struct {
	Result     api.RestoreTestResult `json:"result"`
	FinishedAt time.Time             `json:"finished_at"`
}

func restoreTestFile(stateDir, engine string) string {
	return filepath.Join(stateDir, "restore-test-"+engine+".json")
}

func loadRestoreTests(stateDir string) []restoreTestState {
	files, _ := filepath.Glob(filepath.Join(stateDir, "restore-test-*.json"))
	var out []restoreTestState
	for _, f := range files {
		var s restoreTestState
		if raw, err := os.ReadFile(f); err == nil && json.Unmarshal(raw, &s) == nil && s.Result.Engine != "" {
			out = append(out, s)
		}
	}
	return out
}

func (h restoreTest) params(j api.Job) (api.RestoreTestParams, error) {
	var p api.RestoreTestParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	switch {
	case p.SourceHost == "":
		return p, errors.New("params.source_host is required")
	case p.SourceHost == h.host:
		return p, fmt.Errorf("restore_test restores onto a test server: the target must not be the source %s", p.SourceHost)
	case p.BackupID == "":
		return p, errors.New("params.backup_id is empty: the controller fills in the newest backup when the job is created")
	}
	return p, nil
}

// asRestore turns the job into the restore job it runs.
func (h restoreTest) asRestore(j api.Job, p api.RestoreTestParams) (api.Job, error) {
	mode := api.RestoreNewHost
	if _, err := os.Stat(restoreTestFile(h.stateDir, p.Engine)); err == nil {
		mode = api.RestoreInPlace
	}
	rp := api.RestoreParams{Engine: p.Engine, Mode: mode, BackupID: p.BackupID, SourceHost: p.SourceHost,
		SourceEnv: p.SourceEnv, Until: p.Until, Threads: p.Threads,
		Location: p.Location, Storage: p.Storage, Resolved: p.Resolved, LocalPath: p.LocalPath}
	raw, err := json.Marshal(rp)
	if err != nil {
		return j, err
	}
	j.Params = raw
	return j, nil
}

func (h restoreTest) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := h.params(j)
	if err != nil {
		return err
	}
	rj, err := h.asRestore(j, p)
	if err != nil {
		return err
	}
	if err := h.restore.Precheck(ctx, rj, prog); err != nil {
		if strings.Contains(string(rj.Params), `"mode":"new-host"`) {
			return fmt.Errorf("%w (the first restore_test on a host needs a server without application data; later runs replace what restore_test loaded)", err)
		}
		return err
	}
	return nil
}

// Run restores and runs the restore's own checks, so that the measured time is the time until
// the server is usable again.
func (h restoreTest) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.params(j)
	if err != nil {
		return nil, err
	}
	rj, err := h.asRestore(j, p)
	if err != nil {
		return nil, err
	}
	start := h.now()
	raw, err := h.restore.Run(ctx, rj, prog)
	if err != nil {
		return nil, err
	}
	var res api.RestoreTestResult
	if err := json.Unmarshal(raw, &res.RestoreResult); err != nil {
		return nil, fmt.Errorf("restore result: %w", err)
	}
	// the replaced data belonged to the previous restore_test (or to an empty new server)
	for _, d := range res.OldDirs {
		if !strings.Contains(filepath.Base(d), ".before-restore-") {
			continue
		}
		if err := os.RemoveAll(d); err != nil {
			h.log.Warn("restore_test: removing the replaced data", "dir", d, "err", err)
		}
	}
	res.OldDatadir, res.OldDirs = "", nil
	if err := h.restore.Postcheck(ctx, rj, prog); err != nil {
		return nil, fmt.Errorf("check after the restore: %w", err)
	}
	finished := h.now()
	took := finished.Sub(start)

	res.Source = p.SourceHost
	res.Seconds = took.Seconds()
	if res.Seconds > 0 {
		res.GBPerHour = float64(res.DataBytes) / float64(1<<30) / took.Hours()
	}
	target := api.RTOTarget(p.Engine, res.DataBytes)
	res.RTOTarget = target.Seconds()
	res.RTOExceeded = took > target

	state, err := json.Marshal(restoreTestState{Result: res, FinishedAt: finished})
	if err != nil {
		return nil, err
	}
	f := restoreTestFile(h.stateDir, p.Engine)
	if err := os.WriteFile(f+".tmp", state, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(f+".tmp", f); err != nil {
		return nil, err
	}
	h.done(p.Engine, p.SourceHost, took, target, finished)
	prog(fmt.Sprintf("restored %s of %s in %s (RTO target %s)", humanSize(res.DataBytes), p.SourceHost,
		took.Round(time.Second), target), 1)
	return json.Marshal(res)
}

// Postcheck: Run already ran the restore's checks (they are part of the measured time).
func (h restoreTest) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
