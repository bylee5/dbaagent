package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// Backup policies and schedules (docs/webui.md 6.6). Policies are run by the agents on their
// own clock; schedules are run by the controller, which creates the jobs.

type policyRow struct {
	api.BackupPolicy
	Builtin bool   // no stored row: the built-in default applies
	Key     string // env/host/engine, the ?edit= value
	CanEdit bool
	On      bool // being edited
}

type policyForm struct {
	api.BackupPolicy
	New     bool
	Stored  bool // a stored row: it can be deleted
	Title   string
	Next    []string
	NextErr string
	Applies string // which hosts run this policy
	Hosts   map[api.Env][]string
	Envs    []api.Env // where the caller may edit
}

type scheduleRow struct {
	api.Schedule
	Last      *api.ScheduleRun
	CanToggle bool
	On        bool
}

// runSummary is a schedule run's result in a word, and its chip class.
func runSummary(run *api.ScheduleRun) (string, string) {
	if run == nil {
		return "—", ""
	}
	switch run.Status {
	case api.RunSkipped:
		return "건너뜀", "warn"
	case api.RunDenied:
		return "권한 없음", "bad"
	case api.RunHalted:
		return "halted", "bad"
	}
	var active, failed, ok int
	for st, n := range run.JobStates {
		switch {
		case !st.Terminal():
			active += n
		case st == api.JobSucceeded:
			ok += n
		default:
			failed += n
		}
	}
	switch {
	case active > 0:
		return "진행 중", "run"
	case failed > 0:
		return fmt.Sprintf("실패 %d", failed), "bad"
	case ok > 0:
		return fmt.Sprintf("성공 %d", ok), "ok"
	}
	return run.Status, ""
}

func (r scheduleRow) LastText() string  { t, _ := runSummary(r.Last); return t }
func (r scheduleRow) LastClass() string { _, c := runSummary(r.Last); return c }

// RunText is a run's result for the detail table.
func (d scheduleDetail) RunText(run api.ScheduleRun) string  { t, _ := runSummary(&run); return t }
func (d scheduleDetail) RunClass(run api.ScheduleRun) string { _, c := runSummary(&run); return c }

type scheduleDetail struct {
	Schedule api.Schedule
	Runs     []api.ScheduleRun
	Params   string
}

type scheduleForm struct {
	Envs  []api.Env
	Hosts map[api.Env][]string
	Types []string
}

type policiesView struct {
	Policies     []policyRow
	Form         *policyForm
	Schedules    []scheduleRow
	Detail       *scheduleDetail
	NewSchedule  *scheduleForm
	CanAdd       bool // operator somewhere
	Rules        string
	Errors       []string
	ScheduleNote string
}

// scheduleTypes may be scheduled from the web: restore cannot be scheduled at all (DESIGN 5.3).
var scheduleTypes = []string{policy.JobUpdate, policy.JobAgentUpdate, policy.JobToolUpdate, policy.JobBackup, policy.JobRestoreTest}

func policyKey(p api.BackupPolicy) string {
	return string(p.Env) + "/" + p.Hostname + "/" + p.Engine
}

// cronNext returns the next n times of a cron expression in tz.
func cronNext(expr, tz string, from time.Time, n int) ([]time.Time, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		return nil, fmt.Errorf("invalid tz %q", tz)
	}
	spec, err := cronParser.Parse(expr)
	if err != nil {
		return nil, err
	}
	var out []time.Time
	t := from.In(loc)
	for i := 0; i < n; i++ {
		t = spec.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, errors.New("never fires")
	}
	return out, nil
}

func (s *Server) nextRuns(expr, tz string) ([]string, string) {
	ts, err := cronNext(expr, tz, s.now(), 3)
	if err != nil {
		return nil, err.Error()
	}
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Format("01-02 15:04")
	}
	return out, ""
}

// handleCronPreview: GET /policies/cron?expr=&tz= for the form's next-runs line.
func (s *Server) handleCronPreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tz := q.Get("tz")
	if tz == "" {
		tz = "Asia/Seoul"
	}
	next, msg := s.nextRuns(q.Get("expr"), tz)
	if msg != "" {
		writeJSON(w, http.StatusOK, map[string]string{"error": msg})
		return
	}
	writeJSON(w, http.StatusOK, map[string][]string{"next": next})
}

func (s *Server) handlePoliciesPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := opFrom(r)
	v := policiesView{Rules: webRules(o)}
	var agents []api.Agent
	if err := s.apiGet(r, "/v1/agents", &agents); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	var stored []api.BackupPolicy
	if err := s.apiGet(r, "/v1/backup-policies", &stored); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}

	// hosts by env and by env+engine, for the default rows and "applies to"
	hosts := map[api.Env][]string{}
	engines := map[string][]string{} // env/engine → hosts
	for _, a := range agents {
		hosts[a.Env] = append(hosts[a.Env], a.Hostname)
		if a.Inventory == nil {
			continue
		}
		for _, in := range a.Inventory.Instances {
			k := string(a.Env) + "/" + in.Engine
			engines[k] = append(engines[k], a.Hostname)
		}
	}
	var editable []api.Env
	for _, e := range allEnvs {
		if o.can(e, api.RoleOperator) {
			editable = append(editable, e)
			v.CanAdd = true
		}
	}

	rows := map[string]policyRow{}
	for _, p := range stored {
		rows[policyKey(p)] = policyRow{BackupPolicy: p}
	}
	for k := range engines {
		env, engine, _ := strings.Cut(k, "/")
		p := api.DefaultBackupPolicy(api.Env(env), engine)
		if _, ok := rows[policyKey(p)]; !ok && o.can(p.Env, api.RoleViewer) {
			rows[policyKey(p)] = policyRow{BackupPolicy: p, Builtin: true}
		}
	}
	edit := q.Get("edit")
	for k, row := range rows {
		row.Key, row.CanEdit, row.On = k, o.can(row.Env, api.RoleOperator), k == edit
		v.Policies = append(v.Policies, row)
	}
	sort.Slice(v.Policies, func(i, j int) bool {
		a, b := v.Policies[i], v.Policies[j]
		if a.Env != b.Env {
			return envRank(a.Env) < envRank(b.Env)
		}
		if (a.Hostname == "") != (b.Hostname == "") {
			return a.Hostname == ""
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Engine < b.Engine
	})

	// the form: ?edit=env/host/engine or ?new=1
	if q.Get("new") != "" && v.CanAdd {
		p := api.DefaultBackupPolicy(editable[0], api.EngineMySQL)
		v.Form = &policyForm{BackupPolicy: p, New: true, Title: "정책 추가"}
	} else if edit != "" {
		for _, row := range v.Policies {
			if row.Key == edit && row.CanEdit {
				v.Form = &policyForm{BackupPolicy: row.BackupPolicy, Stored: !row.Builtin}
				v.Form.Title = fmt.Sprintf("정책 수정 · %s %s (%s)", row.Env, row.Engine, orDefault(row.Hostname, "env 기본"))
			}
		}
	}
	if f := v.Form; f != nil {
		f.Envs, f.Hosts = editable, hosts
		f.Next, f.NextErr = s.nextRuns(f.Cron, f.TZ)
		if f.Hostname != "" {
			f.Applies = f.Hostname
		} else if !f.New {
			var own, rest []string
			for _, h := range engines[string(f.Env)+"/"+f.Engine] {
				if _, ok := rows[string(f.Env)+"/"+h+"/"+f.Engine]; ok {
					own = append(own, h)
				} else {
					rest = append(rest, h)
				}
			}
			sort.Strings(rest)
			sort.Strings(own)
			f.Applies = orDefault(strings.Join(rest, ", "), "없음")
			if len(own) > 0 {
				f.Applies += fmt.Sprintf(" (%s는 자체 정책)", strings.Join(own, ", "))
			}
		}
	}

	var scheds []api.Schedule
	if err := s.apiGet(r, "/v1/schedules", &scheds); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	sel := q.Get("schedule")
	for _, sc := range scheds {
		row := scheduleRow{Schedule: sc, CanToggle: o.can(sc.Target.Env, api.RoleOperator), On: sc.ID == sel || sc.Name == sel}
		var d api.ScheduleDetail
		if err := s.apiGet(r, "/v1/schedules/"+url.PathEscape(sc.ID), &d); err == nil {
			if len(d.Runs) > 0 {
				row.Last = &d.Runs[0]
			}
			if row.On {
				v.Detail = &scheduleDetail{Schedule: d.Schedule, Runs: d.Runs, Params: prettyJSON(d.Schedule.Params)}
			}
		}
		v.Schedules = append(v.Schedules, row)
	}
	sort.SliceStable(v.Schedules, func(i, j int) bool {
		a, b := v.Schedules[i], v.Schedules[j]
		if a.Enabled != b.Enabled {
			return a.Enabled
		}
		if envRank(a.Target.Env) != envRank(b.Target.Env) {
			return envRank(a.Target.Env) < envRank(b.Target.Env)
		}
		return a.Name < b.Name
	})
	if sel != "" && v.Detail == nil {
		v.ScheduleNote = "예약 " + sel + "을 찾을 수 없습니다"
	}
	if q.Get("new_schedule") != "" && v.CanAdd {
		v.NewSchedule = &scheduleForm{Envs: editable, Hosts: hosts, Types: scheduleTypes}
	}
	s.render(w, http.StatusOK, "layout", "policies", s.appPage(r, "/policies", v))
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
