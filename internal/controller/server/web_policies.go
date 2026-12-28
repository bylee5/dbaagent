package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// Backup settings and schedules (docs/webui.md 6.6, docs/backup-redesign.md 7). Settings are
// per server, off until someone turns them on, and run by the agents on their own clock;
// schedules are run by the controller, which creates the jobs.

type policyRow struct {
	api.BackupPolicy
	Builtin bool   // no stored row: the built-in default (off) applies
	Key     string // env/host/engine, the ?edit= value
	CanEdit bool
	On      bool // being edited
}

type policyForm struct {
	api.BackupPolicy
	Stored   bool // a stored row: it can be reset to the default
	Title    string
	Next     []string
	NextErr  string
	AdminOff bool // prod: turning backups or PITR off needs admin, which the caller lacks
	Physical bool // physical backups can be chosen (MySQL: Percona XtraBackup, PostgreSQL: pg_basebackup)
	// Incremental: physical incremental backups can be chosen (MySQL)
	Incremental bool
	// PhysicalReady: XtraBackup is installed on the server
	PhysicalReady bool
	Storages      []string // named S3 storages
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
		return "중단됨", "bad"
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
	// Tab is the button pressed: db (the servers' DB backup policies), file (their file backup
	// policies, docs/conf-backup-redesign.md 5) or schedules
	Tab          string
	File         *confPolicyView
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
	v := policiesView{Rules: webRules(o), Tab: q.Get("tab")}
	switch {
	case v.Tab == "file":
		v.File = s.confPolicies(r, &v.Errors)
		s.render(w, http.StatusOK, "layout", "policies", s.appPage(r, "/policies", v))
		return
	case v.Tab == "schedules", q.Get("schedule") != "", q.Get("new_schedule") != "": // links made before the tabs
		v.Tab = "schedules"
	default:
		v.Tab = "db"
	}
	var agents []api.Agent
	if err := s.apiGet(r, "/v1/agents", &agents); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	var stored []api.BackupPolicy
	if err := s.apiGet(r, "/v1/backup-policies", &stored); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}

	// hosts by env, for the schedule form; every server with an engine gets a settings row
	hosts := map[api.Env][]string{}
	var defaults []api.BackupPolicy
	for _, a := range agents {
		hosts[a.Env] = append(hosts[a.Env], a.Hostname)
		if a.Inventory == nil {
			continue
		}
		for _, in := range a.Inventory.Instances {
			if !api.BackupEngine(in.Engine) {
				continue
			}
			p := api.DefaultBackupPolicy(a.Env, in.Engine)
			p.Hostname = a.Hostname
			defaults = append(defaults, p)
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
	for _, p := range defaults {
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
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Engine < b.Engine
	})

	// the form: ?edit=env/host/engine
	if edit != "" {
		for _, row := range v.Policies {
			if row.Key == edit && row.CanEdit {
				v.Form = &policyForm{BackupPolicy: row.BackupPolicy, Stored: !row.Builtin,
					Title:       fmt.Sprintf("백업정책 · %s %s", row.Hostname, row.Engine),
					AdminOff:    row.Env == api.EnvProd && !o.can(row.Env, api.RoleAdmin),
					Physical:    row.Engine == api.EngineMySQL || row.Engine == api.EnginePostgreSQL,
					Incremental: row.Engine == api.EngineMySQL}
				for _, a := range agents {
					if a.Hostname == row.Hostname {
						v.Form.PhysicalReady = v.Form.Physical && missingPhysicalTool(a, row.Engine) == "" && a.Inventory != nil
					}
				}
				var sts []api.Storage
				_ = s.apiGet(r, "/v1/storages", &sts)
				for _, st := range sts {
					if !st.Builtin {
						v.Form.Storages = append(v.Form.Storages, st.Name)
					}
				}
			}
		}
	}
	if f := v.Form; f != nil {
		f.Next, f.NextErr = s.nextRuns(f.Cron, f.TZ)
	}

	var scheds []api.Schedule
	if err := s.apiGet(r, "/v1/schedules", &scheds); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	sel := q.Get("schedule")
	for _, sc := range scheds {
		want := api.RoleOperator
		if !sc.Enabled {
			if need, err := policy.ForJob(sc.JobType, sc.Target.Env, sc.Params); err == nil {
				want = need.MinRole
			} else {
				want = api.RoleAdmin // the API refuses it anyway
			}
		}
		row := scheduleRow{Schedule: sc, CanToggle: o.can(sc.Target.Env, want), On: sc.ID == sel || sc.Name == sel}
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
