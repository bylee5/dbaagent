package mysql

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestParseRestore(t *testing.T) {
	job := func(p string) api.Job { return api.Job{Params: json.RawMessage(p)} }
	ok := `{"mode":"in-place","backup_id":"20261208T223327Z-4420dd"}`
	p, err := parseRestore(job(ok), api.EnvDev, "db1")
	if err != nil || p.SourceHost != "db1" || p.SourceEnv != api.EnvDev {
		t.Fatalf("%+v %v", p, err)
	}
	for _, c := range []struct{ params, want string }{
		{`{"mode":"x","backup_id":"20261208T223327Z-4420dd"}`, "params.mode"},
		{`{"mode":"in-place","backup_id":"../x"}`, "backup_id"},
		{`{"mode":"in-place","backup_id":"20261208T223327Z-4420dd","source_host":"a/b"}`, "source_host"},
		{`{"mode":"in-place","backup_id":"20261208T223327Z-4420dd","source_env":"prod"}`, "not supported yet"},
		{`{"mode":"partial","backup_id":"20261208T223327Z-4420dd"}`, "include"},
		{`{"mode":"partial","backup_id":"20261208T223327Z-4420dd","include":["a.b.c"]}`, "include"},
		{`{"mode":"partial","backup_id":"20261208T223327Z-4420dd","include":["a"],"until":"2026-12-08T00:00:00Z"}`, "partial"},
		{`{"mode":"in-place","backup_id":"20261208T223327Z-4420dd","include":["a"]}`, "only for partial"},
	} {
		if _, err := parseRestore(job(c.params), api.EnvDev, "db1"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.params, err, c.want)
		}
	}
	if _, err := parseRestore(job(`{"mode":"partial","backup_id":"20261208T223327Z-4420dd","include":["app","app.t"]}`), api.EnvDev, "db1"); err != nil {
		t.Error(err)
	}
}

func TestBinlogHelpers(t *testing.T) {
	if n, ok := binlogSeq("mysql-bin.000042"); !ok || n != 42 {
		t.Error(n, ok)
	}
	if _, ok := binlogSeq("mysql-bin.index"); ok {
		t.Error("index has a sequence")
	}
	if resetBinlogSQL("8.0.40") != "RESET MASTER" || resetBinlogSQL("8.4.13") != "RESET BINARY LOGS AND GTIDS" ||
		resetBinlogSQL("9.7.0") != "RESET BINARY LOGS AND GTIDS" {
		t.Error("reset statement")
	}
}
