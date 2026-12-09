package server

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

var scheduleName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

const (
	defaultTZ      = "Asia/Seoul"
	defaultWindow  = 4 * time.Hour
	maxParallelCap = 100
)

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.CreateScheduleRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	now := s.now()
	sc, err := newSchedule(req, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	env := sc.Target.Env
	need, err := policy.ForJob(sc.JobType, env, sc.Params)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, policy.ErrForbidden) {
			status = http.StatusForbidden
		}
		writeErr(w, status, err.Error())
		return
	}
	if !o.can(env, need.MinRole) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s for %s", need.MinRole, env, sc.JobType))
		return
	}
	// a restore_test's params are complete at every run; its source may still have no backup
	if _, err := s.prepareParams(ctx, sc.JobType, env, sc.Params); err != nil && !errors.Is(err, errNoBackup) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if need.NeedConfirm && req.Confirm != sc.Name {
		writeErr(w, http.StatusPreconditionRequired,
			fmt.Sprintf("%s in %s requires --confirm %s (the schedule name)", sc.JobType, env, sc.Name))
		return
	}
	sc.ID, sc.CreatedBy = newID("s-", now), o.User
	if err := s.store.CreateSchedule(ctx, sc); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "schedule.create", sc.ID, env, sc)
	writeJSON(w, http.StatusCreated, sc)
}

// newSchedule validates req and fills in defaults.
func newSchedule(req api.CreateScheduleRequest, now time.Time) (api.Schedule, error) {
	sc := api.Schedule{
		Name: req.Name, Cron: req.Cron, RunAt: req.RunAt, TZ: req.TZ, JobType: req.JobType, Params: req.Params,
		Target: req.Target, MaxParallel: req.MaxParallel, Window: req.Window, HaltOnFailure: !req.NoHalt,
		Misfire: req.Misfire, Enabled: true, CreatedAt: now,
	}
	if !scheduleName.MatchString(sc.Name) {
		return sc, errors.New("name: 1-100 of a-z 0-9 . _ - starting with a letter or digit")
	}
	if err := policy.Schedulable(sc.JobType); err != nil {
		return sc, err
	}
	if !sc.Target.Env.Valid() {
		return sc, errors.New("target env must be prod, stg or dev")
	}
	if sc.TZ == "" {
		sc.TZ = defaultTZ
	}
	if sc.MaxParallel == 0 {
		sc.MaxParallel = 1
	}
	if sc.MaxParallel < 1 || sc.MaxParallel > maxParallelCap {
		return sc, fmt.Errorf("max_parallel must be 1..%d", maxParallelCap)
	}
	if sc.Window == 0 {
		sc.Window = defaultWindow
	}
	if sc.Window < time.Minute || sc.Window > 7*24*time.Hour {
		return sc, errors.New("window must be between 1m and 7d")
	}
	switch sc.Misfire {
	case "":
		sc.Misfire = api.MisfireSkip
	case api.MisfireSkip, api.MisfireRunOnce:
	default:
		return sc, errors.New("misfire must be skip or run_once")
	}
	switch {
	case (sc.Cron == "") == (sc.RunAt == nil):
		return sc, errors.New("give exactly one of cron and run_at")
	case sc.RunAt != nil:
		if sc.RunAt.Before(now.Add(-time.Minute)) {
			return sc, errors.New("run_at is in the past")
		}
		sc.Kind = api.ScheduleOnce
		t := sc.RunAt.UTC()
		sc.RunAt, sc.NextRunAt = &t, &t
	default:
		sc.Kind = api.ScheduleCron
		next, err := nextRun(sc, now)
		if err != nil {
			return sc, err
		}
		sc.NextRunAt = next
	}
	return sc, nil
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	all, err := s.store.ListSchedules(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Schedule{}
	for _, sc := range all {
		if o.can(sc.Target.Env, api.RoleViewer) {
			out = append(out, sc)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetSchedule(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	sc, err := s.store.GetSchedule(ctx, r.PathValue("key"))
	if err == nil && !o.can(sc.Target.Env, api.RoleViewer) {
		err = store.ErrNotFound
	}
	if err != nil {
		s.storeErr(w, err)
		return
	}
	runs, err := s.store.ListScheduleRuns(ctx, sc.ID, 20)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for i := range runs {
		jobs, err := s.store.ListJobs(ctx, store.JobFilter{RunID: runs[i].ID})
		if err != nil {
			s.storeErr(w, err)
			return
		}
		runs[i].JobStates = map[api.JobState]int{}
		for _, j := range jobs {
			runs[i].JobStates[j.State]++
		}
	}
	writeJSON(w, http.StatusOK, api.ScheduleDetail{Schedule: sc, Runs: runs})
}

func (s *Server) handleSetScheduleEnabled(enable bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		o := opFrom(r)
		ctx := r.Context()
		sc, err := s.store.GetSchedule(ctx, r.PathValue("key"))
		if err == nil && !o.can(sc.Target.Env, api.RoleViewer) {
			err = store.ErrNotFound
		}
		if err != nil {
			s.storeErr(w, err)
			return
		}
		// enabling re-arms the schedule, so it needs what creating it needed
		want := api.RoleOperator
		if enable {
			need, err := policy.ForJob(sc.JobType, sc.Target.Env, sc.Params)
			if err != nil {
				writeErr(w, http.StatusForbidden, err.Error())
				return
			}
			want = need.MinRole
		}
		if !o.can(sc.Target.Env, want) {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s", want, sc.Target.Env))
			return
		}
		var next *time.Time
		if enable {
			switch {
			case sc.Kind == api.ScheduleOnce && sc.LastRunAt != nil:
				writeErr(w, http.StatusConflict, "this one-time schedule already ran; create a new one")
				return
			case sc.Kind == api.ScheduleOnce:
				next = sc.RunAt // a passed run_at is handled by the misfire policy
			default:
				// counted from now: slots missed while disabled are not misfires
				if next, err = nextRun(sc, s.now()); err != nil {
					writeErr(w, http.StatusBadRequest, err.Error())
					return
				}
			}
		}
		if err := s.store.SetScheduleEnabled(ctx, sc.ID, enable, next); err != nil {
			s.storeErr(w, err)
			return
		}
		action := "schedule.disable"
		if enable {
			action = "schedule.enable"
		}
		s.audit(ctx, o.User, action, sc.ID, sc.Target.Env, map[string]string{"name": sc.Name})
		sc.Enabled, sc.NextRunAt = enable, next
		writeJSON(w, http.StatusOK, sc)
	}
}
