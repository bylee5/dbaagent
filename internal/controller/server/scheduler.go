package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// cronParser accepts standard 5-field expressions, an optional leading seconds field and
// descriptors such as @daily.
var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// nextRun returns the first slot of sc strictly after t, or nil for a once schedule.
func nextRun(sc api.Schedule, t time.Time) (*time.Time, error) {
	if sc.Kind == api.ScheduleOnce {
		return nil, nil
	}
	loc, err := time.LoadLocation(sc.TZ)
	if err != nil {
		return nil, fmt.Errorf("tz %q: %w", sc.TZ, err)
	}
	spec, err := cronParser.Parse(sc.Cron)
	if err != nil {
		return nil, fmt.Errorf("cron %q: %w", sc.Cron, err)
	}
	n := spec.Next(t.In(loc))
	if n.IsZero() {
		return nil, fmt.Errorf("cron %q never fires", sc.Cron)
	}
	n = n.UTC()
	return &n, nil
}

// plan decides how the due slot of sc is handled at now. Jobs may start in
// [start, start+window). A slot missed by more than the window (controller down) is either
// skipped or run once from now, per the misfire policy. Missed cron slots are collapsed:
// the next slot is the first one after now.
type plan struct {
	slot, start time.Time
	skip        bool
	note        string
	next        *time.Time
}

func planRun(sc api.Schedule, now time.Time) (plan, error) {
	p := plan{slot: *sc.NextRunAt, start: *sc.NextRunAt}
	if late := now.Sub(p.slot); late > sc.Window {
		p.note = fmt.Sprintf("missed by %s (more than the %s window)", late.Round(time.Second), sc.Window)
		if sc.Misfire == api.MisfireRunOnce {
			p.start, p.note = now, p.note+"; running once now"
		} else {
			p.skip = true
		}
	}
	next, err := nextRun(sc, now)
	p.next = next
	return p, err
}

// runScheduler fires due schedules until ctx ends. Several controllers may run it: a slot is
// fired by whoever advances next_run_at first (store.FireSchedule).
func (s *Server) runScheduler(ctx context.Context) {
	t := time.NewTicker(time.Duration(s.cfg.SchedulerInterval))
	defer t.Stop()
	for {
		s.schedulerTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) schedulerTick(ctx context.Context) {
	now := s.now()
	due, err := s.store.DueSchedules(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("scheduler: listing due schedules", "err", err)
		}
		return
	}
	for _, sc := range due {
		if err := s.fire(ctx, sc, now); err != nil && !errors.Is(err, store.ErrConflict) && ctx.Err() == nil {
			s.log.Error("scheduler: fire failed", "schedule", sc.Name, "err", err)
		}
	}
}

func (s *Server) fire(ctx context.Context, sc api.Schedule, now time.Time) error {
	p, err := planRun(sc, now)
	if err != nil {
		// a schedule that cannot compute its next slot would fire on every tick
		s.audit(ctx, "scheduler", "schedule.broken", sc.ID, sc.Target.Env, map[string]string{"name": sc.Name, "err": err.Error()})
		return s.store.SetScheduleEnabled(ctx, sc.ID, false, nil)
	}
	run := api.ScheduleRun{
		ID: newID("r-", now), ScheduleID: sc.ID, RunAt: p.slot, FiredAt: now, Status: api.RunStarted,
		MaxParallel: sc.MaxParallel, HaltOnFailure: sc.HaltOnFailure, Message: p.note,
	}
	var jobs []api.Job
	disable := false
	switch {
	case p.skip:
		run.Status = api.RunSkipped
	default:
		// the creator's role is checked again at every run: revoking it stops the schedule
		if reason := s.scheduleDenied(ctx, sc); reason != "" {
			run.Status, run.Message, disable = api.RunDenied, reason+"; schedule disabled", true
			break
		}
		params, err := s.prepareParams(ctx, sc.JobType, sc.Target.Env, sc.Params)
		if err == nil && sc.JobType == policy.JobBackup {
			params, err = scheduleNote(params, sc.Name)
		}
		if err != nil {
			if !errors.Is(err, errNoBackup) {
				return err
			}
			run.Status, run.Message = api.RunSkipped, strings.TrimPrefix(run.Message+"; "+err.Error(), "; ")
			break
		}
		agents, missing, err := s.scheduleTargets(ctx, sc.Target)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			run.Message = strings.TrimPrefix(run.Message+"; no agent in "+string(sc.Target.Env)+" for "+strings.Join(missing, ","), "; ")
		}
		notAfter := p.start.Add(sc.Window)
		for _, a := range agents {
			nb, na := p.start, notAfter
			jobs = append(jobs, api.Job{
				ID: newID("j-", now), Type: sc.JobType, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
				Params: params, State: api.JobPending, CreatedBy: sc.CreatedBy, CreatedAt: now,
				NotBefore: &nb, NotAfter: &na, ScheduleID: sc.ID, RunID: run.ID,
			})
		}
	}
	if err := s.store.FireSchedule(ctx, store.Fire{
		ScheduleID: sc.ID, ExpectedNext: p.slot, NewNext: p.next, Run: run, Jobs: jobs,
	}); err != nil {
		return err
	}
	if disable {
		if err := s.store.SetScheduleEnabled(ctx, sc.ID, false, nil); err != nil {
			return err
		}
	}
	for _, j := range jobs {
		s.notify.notify(j.AgentID)
	}
	if run.Status == api.RunDenied || run.Status == api.RunSkipped {
		s.alertAbout(sc.Target.Env, sc.Name, notify.Warning, kScheduleSkipped, "예약 실행이 거부되거나 건너뛰었습니다.\n예약: %s\n결과: %s\n내용: %s", sc.Name, run.Status, run.Message)
	}
	s.audit(ctx, "scheduler", "schedule.fire", run.ID, sc.Target.Env,
		map[string]any{"schedule": sc.Name, "status": run.Status, "jobs": len(jobs), "message": run.Message})
	s.log.Info("schedule fired", "schedule", sc.Name, "run", run.ID, "status", run.Status, "jobs", len(jobs), "msg", run.Message)
	return nil
}

// scheduleDenied returns why the schedule's creator may no longer run it, or "".
func (s *Server) scheduleDenied(ctx context.Context, sc api.Schedule) string {
	need, err := policy.ForJob(sc.JobType, sc.Target.Env, sc.Params)
	if err != nil {
		return err.Error()
	}
	roles, err := s.store.ListUserRoles(ctx, sc.CreatedBy)
	if err != nil {
		return "reading roles of " + sc.CreatedBy + ": " + err.Error()
	}
	if !policy.Allows(policy.RoleIn(roles, sc.Target.Env), need.MinRole) {
		return fmt.Sprintf("%s no longer has %s in %s", sc.CreatedBy, need.MinRole, sc.Target.Env)
	}
	return ""
}

// scheduleTargets resolves the target at fire time. Hosts that have no agent in the env are
// returned as missing; they are reported, not fatal.
func (s *Server) scheduleTargets(ctx context.Context, t api.Target) (agents []api.Agent, missing []string, err error) {
	all, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range all {
		if a.Env != t.Env {
			continue
		}
		if len(t.Hosts) == 0 || slices.ContainsFunc(t.Hosts, func(h string) bool { return strings.EqualFold(h, a.Hostname) }) {
			agents = append(agents, a)
		}
	}
	for _, h := range t.Hosts {
		if !slices.ContainsFunc(agents, func(a api.Agent) bool { return strings.EqualFold(h, a.Hostname) }) {
			missing = append(missing, h)
		}
	}
	return agents, missing, nil
}
