package mssql

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestConfigApplyParse(t *testing.T) {
	h := ConfigApply{}
	job := func(p string) api.Job { return api.Job{Params: json.RawMessage(p)} }
	_, v, err := h.parse(job(`{"engine":"mssql","set":{"Cost Threshold for Parallelism":"30"}}`))
	if err != nil || v["cost threshold for parallelism"] != 30 {
		t.Fatal(v, err)
	}
	for _, bad := range []string{
		`{"engine":"mysql","set":{"x":"1"}}`,
		`{"engine":"mssql","set":{}}`,
		`{"engine":"mssql","set":{"xp_cmdshell":"1"}}`,
		`{"engine":"mssql","set":{"show advanced options":"1"}}`,
		`{"engine":"mssql","set":{"max degree of parallelism":"two"}}`,
		`{"engine":"mssql","set":{"x'; drop":"1"}}`,
	} {
		if _, _, err := h.parse(job(bad)); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func TestCheckConfigs(t *testing.T) {
	cur := map[string]sysConfig{
		"cost threshold for parallelism": {Value: 5, InUse: 5, Min: 0, Max: 32767, Dynamic: true, Advanced: true},
		"user connections":               {Value: 0, InUse: 0, Min: 0, Max: 32767, Dynamic: false, Advanced: true},
	}
	if need, err := checkConfigs(cur, map[string]int64{"cost threshold for parallelism": 30, "user connections": 0}, false); err != nil || len(need) != 0 {
		t.Fatalf("dynamic and unchanged: %v %v", need, err)
	}
	_, err := checkConfigs(cur, map[string]int64{"cost threshold for parallelism": 40000, "user connections": 100, "nope": 1}, false)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"outside 0..32767", "needs a SQL Server restart", "nope is not"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%v lacks %q", err, want)
		}
	}
	// with a restart allowed, the static option is returned as needing one (docs/config-apply.md 9.1)
	if need, err := checkConfigs(cur, map[string]int64{"cost threshold for parallelism": 30, "user connections": 100}, true); err != nil || strings.Join(need, ",") != "user connections" {
		t.Fatalf("restart: %v %v", need, err)
	}
}

type fakeServices struct {
	running map[string]bool
	calls   []string
	fail    string
}

func (f *fakeServices) Control(_ context.Context, action, unit string) error {
	f.calls = append(f.calls, action+" "+unit)
	if action+" "+unit == f.fail {
		return errors.New("timed out")
	}
	f.running[unit] = action != "stop"
	return nil
}

func (f *fakeServices) UnitStatus(_ context.Context, unit string) (bool, bool) {
	return f.running[unit], true
}

// TestConfigRestart: SQL Server Agent stops before the restart and starts after it when it
// ran; a named instance's agent service is SQLAgent$<name>.
func TestConfigRestart(t *testing.T) {
	if agentService("MSSQLSERVER") != "SQLSERVERAGENT" || agentService("MSSQL$SQLEXPRESS") != "SQLAgent$SQLEXPRESS" {
		t.Fatal("agent service names")
	}
	ctx := context.Background()
	f := &fakeServices{running: map[string]bool{"MSSQLSERVER": true, "SQLSERVERAGENT": true}}
	h := ConfigApply{Engine: &Engine{}, Services: f}
	if err := h.restart(ctx, Found{Service: "MSSQLSERVER"}, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.calls, ", "); got != "stop SQLSERVERAGENT, restart MSSQLSERVER, start SQLSERVERAGENT" {
		t.Fatalf("calls: %s", got)
	}
	f = &fakeServices{running: map[string]bool{"MSSQL$SQLEXPRESS": true}}
	h.Services = f
	if err := h.restart(ctx, Found{Service: "MSSQL$SQLEXPRESS"}, func(string, float64) {}); err != nil || strings.Join(f.calls, ", ") != "restart MSSQL$SQLEXPRESS" {
		t.Fatalf("agent not running: %v %v", f.calls, err)
	}
	f = &fakeServices{running: map[string]bool{"MSSQLSERVER": true, "SQLSERVERAGENT": true}, fail: "restart MSSQLSERVER"}
	h.Services = f
	if err := h.restart(ctx, Found{Service: "MSSQLSERVER"}, func(string, float64) {}); err == nil || !strings.Contains(err.Error(), "next start") ||
		strings.Join(f.calls, ", ") != "stop SQLSERVERAGENT, restart MSSQLSERVER, start SQLSERVERAGENT" {
		t.Fatalf("failed restart: %v %v", f.calls, err)
	}
	if _, err := (ConfigApply{Engine: &Engine{Server: "127.0.0.1,1433"}}).restartable(); err == nil {
		t.Fatal("restart without a service manager")
	}
	if _, err := (ConfigApply{Engine: &Engine{Server: "127.0.0.1,1433"}, Services: f}).restartable(); err == nil {
		t.Fatal("restart of a container without a Windows service")
	}
}

// TestLabConfigApply: a dynamic advanced option is set and put back; a static one is refused.
func TestLabConfigApply(t *testing.T) {
	e, _ := adoptLab(t)
	ctx := context.Background()
	h := ConfigApply{Engine: e}
	p := func(string, float64) {}
	db, err := e.Open(ctx, "master")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cur, err := readConfigs(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	orig := cur["cost threshold for parallelism"].Value
	set := func(v string) (json.RawMessage, error) {
		j := api.Job{ID: "j-ca", Type: "config_apply", Params: json.RawMessage(`{"engine":"mssql","set":{"cost threshold for parallelism":"` + v + `"}}`)}
		if err := h.Precheck(ctx, j, p); err != nil {
			return nil, err
		}
		return h.Run(ctx, j, p)
	}
	out, err := set("37")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("set: %s", out)
	var r api.ConfigApplyResult
	_ = json.Unmarshal(out, &r)
	if len(r.Options) != 1 || r.Options[0].Running != "37" {
		t.Fatalf("result %s", out)
	}
	now, _ := readConfigs(ctx, db)
	if now["show advanced options"].InUse != cur["show advanced options"].InUse {
		t.Fatal("show advanced options was not put back")
	}
	if _, err := set(strconv.FormatInt(orig, 10)); err != nil {
		t.Fatal("put back:", err)
	}
	j := api.Job{Params: json.RawMessage(`{"engine":"mssql","set":{"user connections":"77"}}`)}
	if err := h.Precheck(ctx, j, p); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("static option: %v", err)
	}
}

// TestLabMask: masking rules on a database restored from another env (docs/masking.md 8).
func TestLabMask(t *testing.T) {
	e, _ := adoptLab(t)
	ctx := context.Background()
	db, err := e.Open(ctx, "master")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"IF DB_ID('dba_masktest') IS NOT NULL DROP DATABASE dba_masktest",
		"CREATE DATABASE dba_masktest",
		"CREATE TABLE dba_masktest.dbo.users (id int PRIMARY KEY, email nvarchar(100), phone varchar(20), name nvarchar(50) NOT NULL, born date)",
		"INSERT INTO dba_masktest.dbo.users VALUES (1, N'kim@corp.example', '010-1234-5678', N'김철수', '1990-01-02'), (2, NULL, '123', N'이영희', NULL)",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	defer db.ExecContext(ctx, "DROP DATABASE dba_masktest")
	rules := []api.MaskRule{
		{DB: "dba_masktest", Table: "users", Column: "email", Method: api.MaskEmail},
		{DB: "dba_masktest", Table: "dbo.users", Column: "phone", Method: api.MaskKeepLast},
		{DB: "dba_masktest", Table: "users", Column: "name", Method: api.MaskFixed, Value: "홍길동"},
		{DB: "dba_masktest", Table: "users", Column: "born", Method: api.MaskNull},
		{DB: "dba_masktest", Table: "orders", Column: "x", Method: api.MaskNull},
		{DB: "other_db", Table: "users", Column: "x", Method: api.MaskNull},
	}
	if err := api.ValidateMaskRules(api.EngineMSSQL, rules); err != nil {
		t.Fatal(err)
	}
	out, err := e.Mask(ctx, rules, "salt1", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", out)
	if out[0].Rows != 1 || out[1].Rows != 2 || out[2].Rows != 2 || out[3].Rows != 1 ||
		out[4].Skipped != "table not restored" || out[5].Skipped != "database not restored" {
		t.Fatalf("%+v", out)
	}
	var email, phone, name string
	if err := db.QueryRowContext(ctx, "SELECT email, phone, name FROM dba_masktest.dbo.users WHERE id = 1").Scan(&email, &phone, &name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(email, "u") || !strings.HasSuffix(email, "@example.invalid") || len(email) != 27 ||
		phone != "*********5678" || name != "홍길동" {
		t.Fatalf("masked: %q %q %q", email, phone, name)
	}
	// a second run changes the (already masked) row again: the job is not skipped
	out2, err := e.Mask(ctx, rules[:1], "salt1", func(string) {})
	if err != nil || out2[0].Rows != 1 {
		t.Fatal(out2, err)
	}
	if _, err := e.Mask(ctx, []api.MaskRule{{DB: "dba_masktest", Table: "users", Column: "name", Method: api.MaskNull}}, "s", func(string) {}); err == nil {
		t.Fatal("null on a NOT NULL column")
	}
}
