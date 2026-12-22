package diag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Policy is one engine's diag policy (docs/diag.md 4.4): fetched every minute and kept on disk,
// so the trigger keeps working while the controller is down. Never fetched, it is off.
type Policy struct {
	Default api.DiagPolicy
	File    string
	Fetch   func(ctx context.Context) (api.DiagPolicy, error)
	Log     *slog.Logger

	mu     sync.Mutex
	loaded bool
	p      api.DiagPolicy
}

// PolicyFile is where the policy of engine is kept.
func PolicyFile(stateDir, engine string) string {
	return filepath.Join(stateDir, "diag-policy-"+engine+".json")
}

// Get returns the current policy.
func (p *Policy) Get() api.DiagPolicy {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.loaded {
		p.loaded = true
		p.p = p.Default
		if b, err := os.ReadFile(p.File); err == nil {
			var v api.DiagPolicy
			if json.Unmarshal(b, &v) == nil && v.Validate() == nil {
				p.p = v
			}
		}
	}
	return p.p
}

func (p *Policy) update(ctx context.Context) {
	v, err := p.Fetch(ctx)
	if err != nil {
		if p.Log != nil {
			p.Log.Debug("diag policy fetch", "engine", p.Default.Engine, "err", err)
		}
		return
	}
	if err := v.Validate(); err != nil {
		if p.Log != nil {
			p.Log.Warn("diag policy refused", "engine", p.Default.Engine, "err", err)
		}
		return
	}
	old := p.Get()
	a, _ := json.Marshal(old)
	b, _ := json.Marshal(v)
	if string(a) == string(b) {
		return
	}
	p.mu.Lock()
	p.p = v
	p.mu.Unlock()
	if os.WriteFile(p.File+".tmp", b, 0o600) == nil {
		_ = os.Rename(p.File+".tmp", p.File)
	}
	if p.Log != nil {
		p.Log.Info("diag policy", "engine", v.Engine, "enabled", v.Enabled, "triggers", len(v.Triggers),
			"run_time_sec", v.RunTimeSec, "cooldown_sec", v.CooldownSec, "max_per_hour", v.MaxPerHour)
	}
}

// Loop fetches the policy every minute.
func (p *Policy) Loop(ctx context.Context) {
	p.Get()
	for {
		p.update(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// Watcher checks one engine's triggers and takes a capture when one fires (docs/diag.md 5.1).
type Watcher struct {
	Engine *Engine
	Policy *Policy
	Cap    *Capturer
	// Up is told whether the check reads the engine (on: the policy is on and the engine ready).
	Up   func(engine string, on, up bool)
	CPU  *CPU
	Idle time.Duration // wait while off; 5 seconds when 0
	Log  *slog.Logger

	recent  []time.Time // capture starts in the last hour
	last    time.Time   // when the last capture ended
	failing bool        // the last check could not read the engine
}

// failed logs the first failure of a run of them; ok logs the end of one.
func (w *Watcher) failed(err error) {
	w.up(true, false)
	if !w.failing && w.Log != nil {
		w.Log.Warn("diag trigger check failing", "engine", w.Engine.Name, "err", err)
	}
	w.failing = true
}

func (w *Watcher) ok() {
	w.up(true, true)
	if w.failing && w.Log != nil {
		w.Log.Info("diag trigger check works again", "engine", w.Engine.Name)
	}
	w.failing = false
}

func (w *Watcher) up(on, up bool) {
	if w.Up != nil {
		w.Up(w.Engine.Name, on, up)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Run checks until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	chk := NewChecker()
	cpu := w.CPU
	if cpu == nil {
		cpu = &CPU{}
	}
	idle := w.Idle
	if idle <= 0 {
		idle = 5 * time.Second
	}
	var conn Conn
	drop := func() {
		if conn != nil {
			conn.Close()
			conn = nil
		}
		chk.Reset()
	}
	defer drop()
	for {
		p := w.Policy.Get()
		every := time.Duration(max(p.IntervalSec, 1)) * time.Second
		if !p.Enabled || len(p.Triggers) == 0 || (w.Engine.Ready != nil && !w.Engine.Ready()) {
			drop()
			w.up(false, false)
			w.failing = false
			if !sleep(ctx, idle) {
				return
			}
			continue
		}
		if conn == nil {
			c, err := w.Engine.Connect(ctx)
			if err != nil {
				w.failed(err)
				if !sleep(ctx, 10*time.Second) {
					return
				}
				continue
			}
			conn = c
		}
		vals, err := conn.Values(ctx, p.Triggers)
		if err != nil {
			drop()
			w.failed(err)
			if !sleep(ctx, every) {
				return
			}
			continue
		}
		w.ok()
		for _, t := range p.Triggers {
			if t.Source == api.DiagSourceCPU {
				if v, ok := cpu.Percent(); ok {
					vals[t.Name] = v
				}
				break // one reading per check
			}
		}
		now := time.Now()
		if fired, fv := chk.Observe(now, p.Triggers, vals); fired != "" {
			w.fire(ctx, p, fired, fv, chk.History(fired, p.Triggers, w.Cap.loc()), now)
			chk.Reset()
		}
		if !sleep(ctx, every) {
			return
		}
	}
}

// fire takes a capture unless the cooldown or the hourly limit holds it back.
func (w *Watcher) fire(ctx context.Context, p api.DiagPolicy, trigger string, vals map[string]float64, hist []byte, now time.Time) {
	keep := w.recent[:0]
	for _, t := range w.recent {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	w.recent = keep
	if !w.last.IsZero() && now.Sub(w.last) < time.Duration(p.CooldownSec)*time.Second || len(w.recent) >= p.MaxPerHour {
		w.Cap.done(w.Engine.Name, trigger, "skipped_limit")
		return
	}
	w.recent = append(w.recent, now)
	_, err := w.Cap.TryCapture(ctx, Request{Engine: w.Engine, Trigger: trigger, Values: vals, History: hist,
		RunTime: time.Duration(p.RunTimeSec) * time.Second, Options: p.Options})
	w.last = time.Now()
	if err != nil && w.Log != nil && !errors.Is(err, context.Canceled) {
		w.Log.Warn("diag capture", "engine", w.Engine.Name, "trigger", trigger, "err", err)
	}
}

// Job is the diag_capture job (docs/diag.md 5.6): a capture now, whatever the policy says.
type Job struct {
	Cap      *Capturer
	Engines  map[string]*Engine
	Policies map[string]*Policy
}

func (h Job) params(j api.Job) (api.DiagCaptureParams, *Engine, error) {
	var p api.DiagCaptureParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, nil, fmt.Errorf("diag_capture params: %w", err)
	}
	e := h.Engines[p.Engine]
	if e == nil {
		return p, nil, fmt.Errorf("diag_capture: engine %q is not managed on this host", p.Engine)
	}
	if p.RunTimeSec < 0 || p.RunTimeSec > 300 {
		return p, nil, fmt.Errorf("diag_capture: run_time_sec %d is out of 1..300", p.RunTimeSec)
	}
	return p, e, nil
}

func (h Job) Precheck(_ context.Context, j api.Job, _ jobrunner.Progress) error {
	_, e, err := h.params(j)
	if err != nil {
		return err
	}
	if e.Ready != nil && !e.Ready() {
		return fmt.Errorf("diag_capture: %s is not managed or was stopped on purpose", e.Name)
	}
	return nil
}

func (h Job) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, e, err := h.params(j)
	if err != nil {
		return nil, err
	}
	run := p.RunTimeSec
	var opt api.DiagOptions
	if pol := h.Policies[p.Engine]; pol != nil {
		cur := pol.Get()
		opt = cur.Options
		if run == 0 {
			run = cur.RunTimeSec
		}
	}
	if run == 0 {
		run = 30
	}
	prog(fmt.Sprintf("collect %s for %d seconds", e.Name, run), 0)
	d, err := h.Cap.Capture(ctx, Request{Engine: e, Trigger: api.DiagManualTrigger, RunTime: time.Duration(run) * time.Second,
		Options: opt, JobID: j.ID, Note: p.Note})
	if err != nil {
		return nil, err
	}
	if d.Status != api.DiagOK {
		return nil, fmt.Errorf("diag capture %s failed: %s", d.ID, d.Message)
	}
	return json.Marshal(api.DiagCaptureResult{CaptureID: d.ID, Size: d.Size, Files: d.Files, Stopped: d.Stopped, Errors: d.Errors})
}

func (Job) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
