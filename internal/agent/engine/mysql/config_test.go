package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestConfigApplyKeys(t *testing.T) {
	file := ServerOptions("[mysqld]\nloose-server_audit_logging = OFF\nlong_query_time=1\n")
	for in, want := range map[string]string{
		"server_audit_logging":       "loose_server_audit_logging",
		"loose-server-audit-logging": "loose_server_audit_logging",
		"long-query-time":            "long_query_time",
		"max_connections":            "max_connections",
		"loose-new_plugin_opt":       "loose_new_plugin_opt",
	} {
		if got := fileKey(file, in); got != want {
			t.Errorf("fileKey(%s) = %s, want %s", in, got, want)
		}
	}
	if liveName("loose_server_audit_logging") != "server_audit_logging" {
		t.Fatal("liveName")
	}
	for v, want := range map[string]string{"ON": "ON", "2": "2", "0.5": "0.5", "CONNECT,QUERY_DDL": "'CONNECT,QUERY_DDL'", "off": "off"} {
		if got := sqlValue(v); got != want {
			t.Errorf("sqlValue(%s) = %s", v, got)
		}
	}
	for _, c := range [][2]string{{"1", "ON"}, {"OFF", "off"}, {"CONNECT,QUERY_DDL", "connect, query_ddl"}, {"2.000000", "2.000000"}, {"3.000000", "3"}} {
		if !sameValue(c[0], c[1]) {
			t.Errorf("sameValue(%q,%q)", c[0], c[1])
		}
	}
	if sameValue("OFF", "ON") {
		t.Fatal("OFF == ON")
	}
	if !isReadOnly(errors.New("Error 1238 (HY000): Variable 'x' is a read only variable")) || isReadOnly(errors.New("Error 1231")) {
		t.Fatal("isReadOnly")
	}
}

func TestConfigApplyParse(t *testing.T) {
	h := ConfigApply{}
	job := func(p api.ConfigApplyParams) api.Job {
		b, _ := json.Marshal(p)
		return api.Job{Params: b}
	}
	ok := api.ConfigPresets["mysql-audit"]
	if _, err := h.parse(job(ok)); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]api.ConfigApplyParams{
		"mongodb":    {Engine: api.EngineMongoDB, Set: map[string]string{"x": "1"}},
		"empty":      {Engine: api.EngineMySQL},
		"datadir":    {Engine: api.EngineMySQL, Set: map[string]string{"datadir": "/tmp"}},
		"gtid":       {Engine: api.EngineMySQL, Set: map[string]string{"loose-gtid-mode": "OFF"}},
		"injection":  {Engine: api.EngineMySQL, Set: map[string]string{"long_query_time": "1'; DROP TABLE x; --"}},
		"newline":    {Engine: api.EngineMySQL, Set: map[string]string{"long_query_time": "1\n[client]"}},
		"bad name":   {Engine: api.EngineMySQL, Set: map[string]string{"a b": "1"}},
		"skip grant": {Engine: api.EngineMySQL, Set: map[string]string{"skip-grant-tables": ""}},
	} {
		if _, err := h.parse(job(p)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// TestReadReplicationLive reads a real server's replication (standalone): DBA_TEST_MYSQL_DSN.
func TestReadReplicationLive(t *testing.T) {
	dsn := os.Getenv("DBA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("DBA_TEST_MYSQL_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, err := readReplication(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if r.Role != api.RoleStandalone || r.LagSeconds != -1 || r.Problem() != "" {
		t.Fatalf("%+v", r)
	}
}
