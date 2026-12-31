package change

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

var kst = time.FixedZone("KST", 9*3600)

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, kst)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseWindow(t *testing.T) {
	for _, s := range []string{"03:00-06:00", "23:00-02:00", " 00:00 - 23:59 "} {
		if _, err := ParseWindow(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", "03:00", "3:00-6:00", "03:00-03:00", "24:00-01:00", "03:60-04:00", "aa:bb-cc:dd"} {
		if _, err := ParseWindow(s); err == nil {
			t.Errorf("%q: want an error", s)
		}
	}
	w, _ := ParseWindow("23:00-02:00")
	if w.Length() != 3*time.Hour || w.String() != "23:00-02:00" {
		t.Errorf("23:00-02:00: length %v, string %s", w.Length(), w)
	}
	for in, want := range map[string][2]string{
		"sat 03:00-06:00":                         {"sat 03:00-06:00", "토 03:00-06:00"},
		"Thu,MON 02:00-04:00":                     {"mon,thu 02:00-04:00", "월·목 02:00-04:00"},
		"sun,mon,tue,wed,thu,fri,sat 03:00-06:00": {"03:00-06:00", "매일 03:00-06:00"},
		"03:00-06:00":                             {"03:00-06:00", "매일 03:00-06:00"},
	} {
		w, err := ParseWindow(in)
		if err != nil || w.String() != want[0] || w.Ko() != want[1] {
			t.Errorf("%q: %q %q %v, want %q", in, w.String(), w.Ko(), err, want)
		}
	}
	for _, s := range []string{"sat", "xyz 03:00-06:00", "sat,, 03:00-06:00"} {
		if _, err := ParseWindow(s); err == nil {
			t.Errorf("%q: want an error", s)
		}
	}
}

func TestWindowNextDays(t *testing.T) {
	sat, _ := ParseWindow("sat 03:00-06:00")
	monThu, _ := ParseWindow("mon,thu 02:00-04:00")
	satNight, _ := ParseWindow("sat 23:00-02:00")
	for _, c := range []struct {
		w          Window
		now        string // 2026-12-11 is a Friday
		start, end string
		inside     bool
	}{
		{sat, "2026-12-11 15:00", "2026-12-12 03:00", "2026-12-12 06:00", false},
		{sat, "2026-12-12 04:00", "2026-12-12 04:00", "2026-12-12 06:00", true},
		{sat, "2026-12-12 05:45", "2026-12-19 03:00", "2026-12-19 06:00", false},
		{monThu, "2026-12-11 15:00", "2026-12-14 02:00", "2026-12-14 04:00", false},
		{monThu, "2026-12-14 05:00", "2026-12-17 02:00", "2026-12-17 04:00", false},
		{satNight, "2026-12-13 01:00", "2026-12-13 01:00", "2026-12-13 02:00", true}, // Sunday 01:00, started Saturday
	} {
		got := c.w.Next(at(c.now), kst)
		if !got.Start.Equal(at(c.start)) || !got.End.Equal(at(c.end)) || got.Now != c.inside {
			t.Errorf("%s at %s: got %s~%s now=%v, want %s~%s now=%v", c.w, c.now,
				got.Start.In(kst).Format("01-02 15:04"), got.End.In(kst).Format("01-02 15:04"), got.Now, c.start, c.end, c.inside)
		}
	}
}

func TestWindowNext(t *testing.T) {
	day, _ := ParseWindow("03:00-06:00")
	night, _ := ParseWindow("23:00-02:00")
	for _, c := range []struct {
		w          Window
		now        string
		start, end string
		inside     bool
	}{
		{day, "2026-12-10 15:00", "2026-12-11 03:00", "2026-12-11 06:00", false},
		{day, "2026-12-11 02:59", "2026-12-11 03:00", "2026-12-11 06:00", false},
		{day, "2026-12-11 03:00", "2026-12-11 03:00", "2026-12-11 06:00", true},
		{day, "2026-12-11 04:00", "2026-12-11 04:00", "2026-12-11 06:00", true},
		{day, "2026-12-11 05:30", "2026-12-11 05:30", "2026-12-11 06:00", true}, // exactly 30 minutes left
		{day, "2026-12-11 05:45", "2026-12-12 03:00", "2026-12-12 06:00", false},
		{day, "2026-12-11 06:00", "2026-12-12 03:00", "2026-12-12 06:00", false},
		{night, "2026-12-10 15:00", "2026-12-10 23:00", "2026-12-11 02:00", false},
		{night, "2026-12-11 01:00", "2026-12-11 01:00", "2026-12-11 02:00", true},
		{night, "2026-12-11 01:40", "2026-12-11 23:00", "2026-12-12 02:00", false},
		{night, "2026-12-10 23:30", "2026-12-10 23:30", "2026-12-11 02:00", true},
	} {
		got := c.w.Next(at(c.now), kst)
		if !got.Start.Equal(at(c.start)) || !got.End.Equal(at(c.end)) || got.Now != c.inside {
			t.Errorf("%s at %s: got %s~%s now=%v, want %s~%s now=%v", c.w, c.now,
				got.Start.In(kst).Format("01-02 15:04"), got.End.In(kst).Format("01-02 15:04"), got.Now, c.start, c.end, c.inside)
		}
	}
}

// mysqlHost has MySQL 8.4.13 running, mysql-shell, mysqld_exporter 0.17.2 and no node_exporter.
func mysqlHost() Host {
	now := at("2026-12-11 15:00")
	return Host{Now: now, LastBackup: map[string]time.Time{"mysql": now.Add(-2 * time.Hour)}, Agent: api.Agent{
		Hostname: "db-stg-01", Env: api.EnvStg, AgentVersion: "0.1.0",
		Inventory: &api.Inventory{
			Packages: []api.InstalledPackage{
				{Name: "mysql", EVR: "2:8.4.13-1.DBA", Latest: "2:8.4.13.1-1.DBA"},
				{Name: "mysql-shell", EVR: "2:26.10.0.1-1.DBA"},
				{Name: "mysqld-exporter", EVR: "2:0.17.2-1.DBA", Latest: "2:0.21.0-1.DBA"},
				{Name: "dba-agent", EVR: "2:0.1.0-1.DBA", Latest: "2:0.1.1-1.DBA"},
			},
			Exporters: []api.ExporterStatus{{Name: "mysqld_exporter", Port: 9104, EVR: "2:0.17.2-1.DBA", Active: true, Enabled: true}},
			Instances: []api.Instance{{Engine: "mysql", Version: "2:8.4.13-1.DBA", Active: true, Managed: true}},
			Available: []api.AvailablePackage{{Name: "node-exporter", Repo: "node-exporter1", Latest: "2:1.9.1-1.DBA"}},
		},
	}}
}

func names(ps []Program) string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name+"["+strings.Join(p.Actions, ",")+"]")
	}
	return strings.Join(out, " ")
}

func TestPrograms(t *testing.T) {
	got := names(Programs(mysqlHost().Agent))
	want := "mysql[update,major,stop,remove,config] mongodb[install] postgresql[install] dba-agent[update,major] mysql-shell[update] percona-xtrabackup[install] pt-binlog-backfill[install] mysqltop[install] aws-cli-v2[install] node_exporter[install] mysqld_exporter[update,major,stop,remove] datadog-agent[install] amazon-cloudwatch-agent[install]"
	if got != want {
		t.Errorf("mysql host:\n got %s\nwant %s", got, want)
	}
	// MySQL and MongoDB side by side: both engines' tools and exporters
	both := mysqlHost().Agent
	both.Inventory.Packages = append(both.Inventory.Packages, api.InstalledPackage{Name: "mongodb", EVR: "8.3.16-1.DBA"})
	both.Inventory.Instances = append(both.Inventory.Instances, api.Instance{Engine: "mongodb", Version: "8.3.16-1.DBA", Active: true, Managed: true})
	got = names(Programs(both))
	for _, w := range []string{"mongodb[update,major,stop,remove,config]", "mongodb-tools[install]", "mongosh[install]", "mongodbtop[install]", "mongodb_exporter[install]", "mysql-shell[update]", "mysqld_exporter[update,major,stop,remove]"} {
		if !strings.Contains(got, w) {
			t.Errorf("both engines: %s missing in\n%s", w, got)
		}
	}
	empty := names(Programs(api.Agent{AgentVersion: "0.1.0", Inventory: &api.Inventory{}}))
	if want := "mysql[install] mongodb[install] postgresql[install] dba-agent[update,major] aws-cli-v2[install] node_exporter[install] datadog-agent[install] amazon-cloudwatch-agent[install]"; empty != want {
		t.Errorf("empty host:\n got %s\nwant %s", empty, want)
	}
	for _, p := range Programs(mysqlHost().Agent) {
		if p.Name == "datadog-agent" && p.Kind != KindMonitor {
			t.Errorf("datadog-agent kind %s", p.Kind)
		}
	}
}

func stepsOf(steps []api.PlanStep) string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Program+":"+s.Action+"="+s.Type)
	}
	return strings.Join(out, " ")
}

func TestPlanConfig(t *testing.T) {
	steps, blocks := Plan(mysqlHost(), []api.ChangeItem{{Program: "mysql", Action: api.ActionConfig,
		Settings: map[string]string{"long_query_time": "2", "slow_query_log": "ON"}, Restart: true}})
	if len(blocks) > 0 || len(steps) != 1 {
		t.Fatal(steps, blocks)
	}
	s := steps[0]
	var p api.ConfigApplyParams
	_ = json.Unmarshal(s.Params, &p)
	if s.Type != "config_apply" || p.Engine != "mysql" || !p.Restart || p.Set["long_query_time"] != "2" ||
		s.To != "long_query_time=2, slow_query_log=ON" || !strings.Contains(s.Impact, "재시작") {
		t.Fatalf("%+v %+v", s, p)
	}
	if _, blocks := Plan(mysqlHost(), []api.ChangeItem{{Program: "mysql", Action: api.ActionConfig}}); len(blocks) == 0 {
		t.Fatal("config without settings planned")
	}
	if _, blocks := Plan(mysqlHost(), []api.ChangeItem{{Program: "mongodb", Action: api.ActionConfig, Settings: map[string]string{"a.b": "1"}}}); len(blocks) == 0 {
		t.Fatal("config of an engine not installed planned")
	}
}

func TestPlanOrder(t *testing.T) {
	// chosen in the screen's order; the plan sorts them (docs/server-edit.md 4.1)
	steps, blocks := Plan(mysqlHost(), []api.ChangeItem{
		{Program: "dba-agent", Action: "update", Version: "0.1.1"},
		{Program: "mysqld_exporter", Action: "stop"},
		{Program: "mysql", Action: "update", Version: "8.4.13.1"},
		{Program: "node_exporter", Action: "install", Version: "1.9.1"},
		{Program: "mysql-shell", Action: ""}, // keep
	})
	if len(blocks) > 0 {
		t.Fatalf("blocks: %v", blocks)
	}
	want := "mysql:update=update node_exporter:install=exporter_install mysqld_exporter:stop=service dba-agent:update=agent_update"
	if got := stepsOf(steps); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	for i, s := range steps {
		if s.Step != i+1 || s.Impact == "" || len(s.Params) == 0 {
			t.Errorf("step %d: %+v", i+1, s)
		}
	}
	if steps[0].MinLeftMinutes != 30 || steps[1].MinLeftMinutes != 5 {
		t.Errorf("min left: %d %d", steps[0].MinLeftMinutes, steps[1].MinLeftMinutes)
	}
	if string(steps[2].Params) != `{"program":"mysqld_exporter","action":"stop"}` {
		t.Errorf("service params: %s", steps[2].Params)
	}
	role, confirm, err := Requirement(steps, api.EnvProd)
	if err != nil || role != api.RoleOperator || !confirm {
		t.Errorf("prod requirement: %s %v %v", role, confirm, err)
	}
	role, confirm, _ = Requirement(steps, api.EnvStg)
	if role != api.RoleOperator || confirm {
		t.Errorf("stg requirement: %s %v", role, confirm)
	}
}

func TestPlanEngineRemove(t *testing.T) {
	h := mysqlHost()
	steps, blocks := Plan(h, []api.ChangeItem{{Program: "mysql", Action: "remove"}})
	if len(blocks) > 0 {
		t.Fatalf("blocks: %v", blocks)
	}
	// stop first, then the engine's exporter and tool, then the engine
	// the backup tool goes with the engine, in the engine_remove step: the agent keeps it
	// while the engine is installed
	want := "mysqld_exporter:remove=exporter_remove mysql:stop=service mysql:remove=engine_remove"
	if got := stepsOf(steps); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if last := steps[len(steps)-1]; last.Auto != "" || !strings.Contains(last.Impact, "mysql-shell") {
		t.Errorf("engine step: %+v", last)
	}
	for _, s := range steps[:2] {
		if s.Auto == "" {
			t.Errorf("%s:%s should say why it was added", s.Program, s.Action)
		}
	}
	role, confirm, _ := Requirement(steps, api.EnvDev)
	if role != api.RoleAdmin || !confirm {
		t.Errorf("engine remove needs admin and confirm in dev too: %s %v", role, confirm)
	}

	h.LastBackup = map[string]time.Time{"mysql": h.Now.Add(-25 * time.Hour)}
	if _, blocks := Plan(h, []api.ChangeItem{{Program: "mysql", Action: "remove"}}); !hasBlock(blocks, "24시간") {
		t.Errorf("old backup: blocks %v", blocks)
	}
	if _, blocks := Plan(mysqlHost(), []api.ChangeItem{{Program: "mysql", Action: "remove"}, {Program: "mysql-shell", Action: "update"}}); !hasBlock(blocks, "함께 삭제") {
		t.Errorf("updating a tool of a removed engine: blocks %v", blocks)
	}
}

func hasBlock(blocks []string, part string) bool {
	for _, b := range blocks {
		if strings.Contains(b, part) {
			return true
		}
	}
	return false
}

func TestPlanBlocks(t *testing.T) {
	for _, c := range []struct {
		name  string
		items []api.ChangeItem
		want  string
	}{
		{"nothing", nil, "고른 작업이 없습니다"},
		{"unknown program", []api.ChangeItem{{Program: "redis", Action: "install"}}, "다룰 수 없는"},
		{"install installed", []api.ChangeItem{{Program: "mysqld_exporter", Action: "install"}}, "설치 할 수 없습니다"},
		{"update missing", []api.ChangeItem{{Program: "node_exporter", Action: "update"}}, "업그레이드 할 수 없습니다"},
		{"stop running agent", []api.ChangeItem{{Program: "dba-agent", Action: "stop"}}, "업그레이드만"},
		{"remove backup tool", []api.ChangeItem{{Program: "mysql-shell", Action: "remove"}}, "DB백업 도구"},
		{"start running", []api.ChangeItem{{Program: "mysql", Action: "start"}}, "시작 할 수 없습니다"},
		{"twice", []api.ChangeItem{{Program: "mysql", Action: "update"}, {Program: "mysql", Action: "stop"}}, "한 번만"},
	} {
		_, blocks := Plan(mysqlHost(), c.items)
		if !hasBlock(blocks, c.want) {
			t.Errorf("%s: blocks %v, want one with %q", c.name, blocks, c.want)
		}
	}
}

func TestPlanEngineInstall(t *testing.T) {
	h := Host{Now: at("2026-12-11 15:00"), Agent: api.Agent{Env: api.EnvDev, AgentVersion: "0.1.0", Inventory: &api.Inventory{}}}
	steps, blocks := Plan(h, []api.ChangeItem{
		{Program: "node_exporter", Action: "install"},
		{Program: "mongodb", Action: "install", Repo: "mongodb83", Version: "8.3.16"},
	})
	if len(blocks) > 0 {
		t.Fatalf("blocks: %v", blocks)
	}
	if got := stepsOf(steps); got != "mongodb:install=install node_exporter:install=exporter_install" {
		t.Errorf("got %s", got)
	}
	if _, blocks := Plan(h, []api.ChangeItem{{Program: "mysql", Action: "install"}}); !hasBlock(blocks, "저장소") {
		t.Errorf("no repo: %v", blocks)
	}
	if _, blocks := Plan(h, []api.ChangeItem{{Program: "mysql", Action: "install", Repo: "mongodb83"}}); !hasBlock(blocks, "저장소가 아닙니다") {
		t.Errorf("wrong repo: %v", blocks)
	}
	// both engines at once, and a second engine next to a running one
	steps, blocks = Plan(h, []api.ChangeItem{{Program: "mysql", Action: "install", Repo: "mysql84", Version: "8.4.13"},
		{Program: "mongodb", Action: "install", Repo: "mongodb83", Version: "8.3.16"}})
	if len(blocks) > 0 || stepsOf(steps) != "mongodb:install=install mysql:install=install" && stepsOf(steps) != "mysql:install=install mongodb:install=install" {
		t.Errorf("two engines: %s %v", stepsOf(steps), blocks)
	}
	my := mysqlHost()
	my.Agent.Inventory.Available = append(my.Agent.Inventory.Available, api.AvailablePackage{Name: "mongodb", Repo: "mongodb83", Latest: "8.3.16-1.DBA"})
	steps, blocks = Plan(my, []api.ChangeItem{{Program: "mongodb", Action: "install", Repo: "mongodb83", Version: "8.3.16"}})
	if len(blocks) > 0 || stepsOf(steps) != "mongodb:install=install" {
		t.Errorf("mongodb next to mysql: %s %v", stepsOf(steps), blocks)
	}
}

func TestStoppedExporterCanStart(t *testing.T) {
	h := mysqlHost()
	h.Agent.Inventory.Exporters[0].Active, h.Agent.Inventory.Exporters[0].Stopped = false, true
	steps, blocks := Plan(h, []api.ChangeItem{{Program: "mysqld_exporter", Action: "start"}})
	if len(blocks) > 0 || len(steps) != 1 || steps[0].Type != policy.JobService {
		t.Errorf("steps %v blocks %v", steps, blocks)
	}
}

func TestCommand(t *testing.T) {
	got := Command("db-stg-01", "maintenance", []api.ChangeItem{
		{Program: "node_exporter", Action: "install", Version: "1.9.1"},
		{Program: "mysqld_exporter", Action: "stop"},
		{Program: "mysql-shell"},
		{Program: "mysql", Action: "update", Version: "8.4.13", AllowDowngrade: true},
	})
	want := "dbactl change apply --host db-stg-01 --at maintenance --item node_exporter:install:1.9.1 --item mysqld_exporter:stop --item mysql:update:8.4.13 --allow-downgrade"
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

func TestMajorPlan(t *testing.T) {
	h := mysqlHost()
	for _, p := range Programs(h.Agent) {
		switch p.Name {
		case "mysql":
			if strings.Join(p.MajorRepos, ",") != "mysql97" {
				t.Errorf("mysql major repos %v", p.MajorRepos)
			}
		case "mysqld_exporter":
			if p.Repo != "mysqld-exporter0" || strings.Join(p.MajorRepos, ",") != "mysqld-exporter1" {
				t.Errorf("mysqld_exporter repo %s major %v", p.Repo, p.MajorRepos)
			}
		case "mysql-shell": // mysqlsh has no major in its repository ID
			if len(p.MajorRepos) != 0 {
				t.Errorf("mysql-shell major %v", p.MajorRepos)
			}
		}
	}
	// the engine's only path is the default; the exporter goes after the engine
	steps, blocks := Plan(h, []api.ChangeItem{{Program: "mysqld_exporter", Action: api.ActionMajor}, {Program: "mysql", Action: api.ActionMajor}})
	if len(blocks) > 0 || len(steps) != 2 {
		t.Fatalf("plan: %v %+v", blocks, steps)
	}
	if s := steps[0]; s.Program != "mysql" || s.Type != "major_upgrade" || s.MinLeftMinutes != 60 || s.To != "mysql97" ||
		string(s.Params) != `{"program":"mysql","repo":"mysql97"}` || strings.Contains(s.Impact, "경고") {
		t.Errorf("engine step %+v %s", s, s.Params)
	}
	if s := steps[1]; s.Program != "mysqld_exporter" || s.MinLeftMinutes != 5 || string(s.Params) != `{"program":"mysqld_exporter","repo":"mysqld-exporter1"}` {
		t.Errorf("exporter step %+v %s", s, s.Params)
	}
	// two majors at once and the wrong family are blocked; an old backup only warns
	for _, repo := range []string{"mysql2610", "mongodb90", "mysql84"} {
		if _, blocks := Plan(h, []api.ChangeItem{{Program: "mysql", Action: api.ActionMajor, Repo: repo}}); len(blocks) == 0 {
			t.Errorf("%s: not blocked", repo)
		}
	}
	h.LastBackup = nil
	steps, blocks = Plan(h, []api.ChangeItem{{Program: "mysql", Action: api.ActionMajor, Repo: "mysql97", Version: "9.7.0"}})
	if len(blocks) > 0 || !strings.Contains(steps[0].Impact, "24시간 안에 성공한 전체 DB백업이 없습니다") || steps[0].To != "mysql97 9.7.0" {
		t.Errorf("no backup: %v %+v", blocks, steps)
	}
	if c := Command("db-stg-01", "", []api.ChangeItem{{Program: "mysql", Action: api.ActionMajor, Repo: "mysql97"}}); !strings.Contains(c, "mysql:major@mysql97") {
		t.Errorf("command %s", c)
	}
}
