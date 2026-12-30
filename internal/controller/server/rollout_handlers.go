package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/change"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Rollouts (docs/package-view.md 6): one program action on many servers, one change per
// server, run max_parallel at a time and env by env, halted when a server fails.

// maxRolloutParallel caps max_parallel.
const maxRolloutParallel = 20

// rolloutForbidden reports why an action may not be rolled out: engines are installed,
// removed and stopped one server at a time.
func rolloutForbidden(program, action string) string {
	for _, e := range change.Engines {
		if program == e && (action == api.ActionInstall || action == api.ActionRemove || action == api.ActionStop) {
			return fmt.Sprintf("엔진 %s %s은(는) 롤아웃으로 할 수 없습니다: 서버 편집에서 한 대씩 하세요", program, action)
		}
	}
	return ""
}

func rolloutItem(req api.RolloutRequest) api.ChangeItem {
	return api.ChangeItem{Program: req.Program, Action: req.Action, Version: req.Version, Repo: req.Repo,
		AllowDowngrade: req.AllowDowngrade, Settings: req.Settings, Restart: req.Restart}
}

// rolloutCommand is the rollout as a dbactl command.
func rolloutCommand(req api.RolloutRequest, hosts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "dbactl rollout apply --program %s --action %s", req.Program, req.Action)
	if req.Version != "" {
		fmt.Fprintf(&b, " --version %s", req.Version)
	}
	if req.Repo != "" {
		fmt.Fprintf(&b, " --repo %s", req.Repo)
	}
	if req.AllowDowngrade {
		b.WriteString(" --allow-downgrade")
	}
	keys := make([]string, 0, len(req.Settings))
	for k := range req.Settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, " --set '%s=%s'", k, req.Settings[k])
	}
	if req.Restart {
		b.WriteString(" --restart")
	}
	fmt.Fprintf(&b, " --at %s --hosts %s", req.When, strings.Join(hosts, ","))
	if req.MaxParallel > 1 {
		fmt.Fprintf(&b, " --max-parallel %d", req.MaxParallel)
	}
	if req.ContinueOnFailure {
		b.WriteString(" --continue-on-failure")
	}
	if req.NoEnvOrder {
		b.WriteString(" --no-env-order")
	}
	return b.String()
}

// planRollout plans req for operator o at now: a change plan per host, and which hosts are
// left out and why.
func (s *Server) planRollout(ctx context.Context, o operator, req api.RolloutRequest, now time.Time) (api.RolloutPlan, map[string]api.Agent, error) {
	p := api.RolloutPlan{RolloutRequest: req}
	if p.MaxParallel == 0 {
		p.MaxParallel = 1
	}
	agents := map[string]api.Agent{}
	switch {
	case req.Program == "" || req.Action == "":
		return p, nil, errors.New("program and action are required")
	case len(req.Hosts) == 0:
		return p, nil, errors.New("no hosts")
	case p.MaxParallel < 1 || p.MaxParallel > maxRolloutParallel:
		return p, nil, fmt.Errorf("max_parallel must be 1..%d", maxRolloutParallel)
	case req.When != api.ChangeNow && req.When != api.ChangeMaintenance:
		return p, nil, fmt.Errorf("when must be %s or %s", api.ChangeNow, api.ChangeMaintenance)
	}
	if why := rolloutForbidden(req.Program, req.Action); why != "" {
		p.Blocks = append(p.Blocks, why)
	}
	active, err := s.store.ListChanges(ctx, store.ChangeFilter{Active: true})
	if err != nil {
		return p, nil, err
	}
	busy := map[string]string{}
	for _, c := range active {
		busy[c.AgentID] = c.ID
	}
	confirm := map[api.Env]bool{}
	seen := map[string]bool{}
	for _, h := range req.Hosts {
		h = strings.TrimSpace(h)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		t := api.RolloutTarget{ChangePlan: api.ChangePlan{Hostname: h, When: req.When}}
		a, err := s.store.GetAgentByHostname(ctx, h)
		switch {
		case errors.Is(err, store.ErrNotFound):
			t.Excluded = "등록된 서버가 아닙니다"
		case err != nil:
			return p, nil, err
		case !o.can(a.Env, api.RoleViewer):
			t.Env, t.Excluded = a.Env, "권한 없음"
		}
		if t.Excluded == "" {
			t.ChangePlan, err = s.planChange(ctx, a, api.ChangeRequest{Hostname: h, When: req.When,
				Items: []api.ChangeItem{rolloutItem(req)}}, now)
			if err != nil {
				return p, nil, err
			}
			switch {
			case busy[a.ID] != "":
				t.Excluded = "진행 중인 배포 " + busy[a.ID]
			case len(t.Blocks) > 0:
				t.Excluded = strings.Join(t.Blocks, "; ")
			case len(t.Steps) == 0:
				t.Excluded = "할 일 없음"
			case !o.can(a.Env, t.MinRole):
				t.Excluded = fmt.Sprintf("%s 권한 필요 (%s)", t.MinRole, a.Env)
			}
		}
		if t.Excluded == "" {
			agents[h] = a
			if t.NeedConfirm {
				confirm[a.Env] = true
			}
		}
		p.Targets = append(p.Targets, t)
	}
	sort.SliceStable(p.Targets, func(i, k int) bool {
		a, b := p.Targets[i], p.Targets[k]
		if (a.Excluded == "") != (b.Excluded == "") {
			return a.Excluded == ""
		}
		if ra, rb := envRank(a.Env), envRank(b.Env); ra != rb {
			return ra > rb // dev first, the order the rollout runs in
		}
		return a.Hostname < b.Hostname
	})
	var included []string
	for _, t := range p.Targets {
		if t.Excluded == "" {
			included = append(included, t.Hostname)
		}
	}
	p.Included = len(included)
	if p.Included == 0 {
		p.Blocks = append(p.Blocks, "대상 서버가 없습니다")
	}
	var envs []string
	for _, e := range []api.Env{api.EnvDev, api.EnvStg, api.EnvProd} {
		if confirm[e] {
			envs = append(envs, string(e))
		}
	}
	p.ConfirmWith = strings.Join(envs, ",")
	p.Command = rolloutCommand(p.RolloutRequest, included)
	return p, agents, nil
}

func (s *Server) handleCreateRollout(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.RolloutRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	now := s.now()
	p, agents, err := s.planRollout(ctx, o, req, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.URL.Query().Get("dry_run") != "" {
		writeJSON(w, http.StatusOK, p)
		return
	}
	if len(p.Blocks) > 0 {
		writeErr(w, http.StatusBadRequest, strings.Join(p.Blocks, "; "))
		return
	}
	if p.ConfirmWith != "" && strings.ReplaceAll(req.Confirm, " ", "") != p.ConfirmWith {
		writeErr(w, http.StatusPreconditionRequired, "this rollout requires --confirm "+p.ConfirmWith)
		return
	}
	ro := api.Rollout{ID: newID("r-", now), Program: req.Program, Action: req.Action, Version: req.Version, Repo: req.Repo,
		When: req.When, MaxParallel: p.MaxParallel, ContinueOnFailure: req.ContinueOnFailure, NoEnvOrder: req.NoEnvOrder,
		State: api.RolloutRunning, CreatedBy: o.User, CreatedAt: now, Excluded: map[string]string{}}
	var changes []api.Change
	var jobs [][]api.Job
	for _, t := range p.Targets {
		if t.Excluded != "" {
			ro.Excluded[t.Hostname] = t.Excluded
			continue
		}
		a := agents[t.Hostname]
		c := api.Change{ID: newID("c-", now), RolloutID: ro.ID, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
			CreatedBy: o.User, CreatedAt: now, When: req.When, NotBefore: t.NotBefore, NotAfter: t.NotAfter,
			State: api.ChangePending, Items: []api.ChangeItem{rolloutItem(req)}, Steps: t.Steps}
		var js []api.Job
		for _, st := range t.Steps {
			nb := t.NotBefore
			na := t.NotAfter.Add(-time.Duration(st.MinLeftMinutes) * time.Minute)
			js = append(js, api.Job{ID: newID("j-", now), Type: st.Type, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
				Params: st.Params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now, NotBefore: &nb, NotAfter: &na,
				ChangeID: c.ID, Step: st.Step})
		}
		changes = append(changes, c)
		jobs = append(jobs, js)
	}
	if len(ro.Excluded) == 0 {
		ro.Excluded = nil
	}
	if err := s.store.CreateRollout(ctx, ro, changes, jobs); err != nil {
		s.storeErr(w, err)
		return
	}
	envs := map[api.Env]bool{}
	for _, c := range changes {
		s.notify.notify(c.AgentID)
		envs[c.Env] = true
		s.audit(ctx, o.User, "change.create", c.ID, c.Env, map[string]any{"host": c.Hostname, "when": c.When,
			"not_before": c.NotBefore, "items": c.Items, "steps": len(c.Steps), "rollout": ro.ID})
	}
	for e := range envs {
		s.audit(ctx, o.User, "rollout.create", ro.ID, e, map[string]any{"program": ro.Program, "action": ro.Action,
			"version": ro.Version, "when": ro.When, "hosts": p.Included, "max_parallel": ro.MaxParallel,
			"continue_on_failure": ro.ContinueOnFailure, "no_env_order": ro.NoEnvOrder})
	}
	ro, err = s.store.GetRollout(ctx, ro.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ro)
}

// visibleRollout keeps the changes o may see; false when o sees none of them.
func visibleRollout(o operator, ro api.Rollout) (api.Rollout, bool) {
	var cs []api.Change
	for _, c := range ro.Changes {
		if o.can(c.Env, api.RoleViewer) {
			cs = append(cs, c)
		}
	}
	if len(cs) == 0 && len(ro.Changes) > 0 {
		return ro, false
	}
	ro.Changes = cs
	return ro, true
}

func (s *Server) handleListRollouts(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.RolloutFilter{Active: q.Get("active") != ""}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		f.Limit = n
	}
	rs, err := s.store.ListRollouts(r.Context(), f)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Rollout{}
	for _, ro := range rs {
		if v, ok := visibleRollout(o, ro); ok {
			out = append(out, v)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetRollout(w http.ResponseWriter, r *http.Request) {
	ro, err := s.store.GetRollout(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	v, ok := visibleRollout(opFrom(r), ro)
	if !ok {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleCancelRollout(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	ro, err := s.store.GetRollout(ctx, r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if _, ok := visibleRollout(o, ro); !ok {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if api.RolloutDone(ro.State) {
		writeErr(w, http.StatusConflict, "rollout is "+ro.State)
		return
	}
	for _, c := range ro.Changes {
		if !api.ChangeDone(c.State) && !o.can(c.Env, api.RoleOperator) {
			writeErr(w, http.StatusForbidden, "operator role required in "+string(c.Env))
			return
		}
	}
	now := s.now()
	n := 0
	envs := map[api.Env]bool{}
	for _, c := range ro.Changes {
		envs[c.Env] = true
		if api.ChangeDone(c.State) {
			continue
		}
		_, k, err := s.store.StopChange(ctx, c.ID, api.ChangeCanceled, "rollout canceled by "+o.User, now)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		n += k
	}
	ro, err = s.store.EndRollout(ctx, ro.ID, api.RolloutCanceled, "canceled by "+o.User+": "+rolloutSummary(ro.Changes), now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	for e := range envs {
		s.audit(ctx, o.User, "rollout.cancel", ro.ID, e, map[string]any{"canceled_jobs": n})
	}
	writeJSON(w, http.StatusOK, ro)
}

// rolloutSummary counts a rollout's changes by state, e.g. "succeeded 3, failed 1".
func rolloutSummary(cs []api.Change) string {
	n := map[string]int{}
	for _, c := range cs {
		n[c.State]++
	}
	var parts []string
	for _, st := range []string{api.ChangeSucceeded, api.ChangeFailed, api.ChangeExpired, api.ChangeDenied,
		api.ChangeCanceled, api.ChangeRunning, api.ChangePending} {
		if n[st] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", st, n[st]))
		}
	}
	return strings.Join(parts, ", ")
}

// rolloutFailed reports whether a change's end halts its rollout: a server failed,
// expired or was denied. A change canceled by hand does not.
func rolloutFailed(state string) bool {
	return state == api.ChangeFailed || state == api.ChangeExpired || state == api.ChangeDenied
}

// settleRollout runs after a change of rollout id ended: unless the rollout continues on
// failure, a failed server cancels the servers that have not started; when every change is
// done the rollout ends. Errors are logged.
func (s *Server) settleRollout(ctx context.Context, id string) {
	ro, err := s.store.GetRollout(ctx, id)
	if err != nil || api.RolloutDone(ro.State) {
		return
	}
	now := s.now()
	if !ro.ContinueOnFailure {
		var bad *api.Change
		for i, c := range ro.Changes {
			if rolloutFailed(c.State) {
				bad = &ro.Changes[i]
				break
			}
		}
		if bad != nil {
			halted := 0
			for _, c := range ro.Changes {
				if api.ChangeDone(c.State) || changeStarted(c) {
					continue
				}
				msg := fmt.Sprintf("rollout halted: %s %s", bad.Hostname, bad.State)
				if _, _, err := s.store.StopChange(ctx, c.ID, api.ChangeCanceled, msg, now); err != nil {
					s.log.Error("halting rollout", "rollout", id, "change", c.ID, "err", err)
					return
				}
				halted++
			}
			if halted > 0 {
				s.log.Info("rollout halted", "rollout", id, "host", bad.Hostname, "canceled", halted)
				if ro, err = s.store.GetRollout(ctx, id); err != nil {
					return
				}
			}
		}
	}
	state := api.RolloutSucceeded
	for _, c := range ro.Changes {
		if !api.ChangeDone(c.State) {
			return
		}
		if c.State != api.ChangeSucceeded {
			state = api.RolloutFailed
		}
	}
	ro, err = s.store.EndRollout(ctx, id, state, rolloutSummary(ro.Changes), now)
	if err != nil {
		s.log.Error("ending rollout", "rollout", id, "err", err)
		return
	}
	s.log.Info("rollout done", "rollout", id, "state", ro.State, "msg", ro.Message)
	envs := map[api.Env]bool{}
	for _, c := range ro.Changes {
		envs[c.Env] = true
	}
	for e := range envs {
		s.audit(ctx, "controller", "rollout."+ro.State, ro.ID, e, map[string]any{"message": ro.Message})
		if ro.State != api.RolloutSucceeded {
			s.alertAbout(e, ro.ID, notify.Warning, kRolloutFailed, "롤아웃이 끝나지 못했습니다.\n롤아웃: %s (%s %s)\n결과: %s\n내용: %s", ro.ID, ro.Program, ro.Action, ro.State, ro.Message)
		}
	}
}

func changeStarted(c api.Change) bool {
	for _, j := range c.Jobs {
		if j.State != api.JobPending {
			return true
		}
	}
	return false
}

// settleActiveRollouts settles every running rollout (the monitor calls it).
func (s *Server) settleActiveRollouts(ctx context.Context) {
	rs, err := s.store.ListRollouts(ctx, store.RolloutFilter{Active: true})
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("monitor: listing rollouts", "err", err)
		}
		return
	}
	for _, ro := range rs {
		s.settleRollout(ctx, ro.ID)
	}
}
