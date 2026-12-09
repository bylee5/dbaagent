package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestSourcePrefix(t *testing.T) {
	ok := api.Job{ID: "j1", AgentID: "a1", Env: api.EnvStg, Type: "restore_test", State: api.JobRunning,
		Params: json.RawMessage(`{"engine":"mysql","source_host":"db1","source_env":"prod","backup_id":"x"}`)}
	p, err := sourcePrefix(ok, "a1")
	if err != nil || p != "backups/prod/db1/mysql/" {
		t.Fatalf("%q %v", p, err)
	}
	same := ok
	same.Type, same.Params = "restore", json.RawMessage(`{"engine":"mongodb","source_host":"db2","mode":"new-host"}`)
	if p, err := sourcePrefix(same, "a1"); err != nil || p != "backups/stg/db2/mongodb/" {
		t.Fatalf("source_env defaults to the job's env: %q %v", p, err)
	}
	for _, c := range []struct {
		mod  func(*api.Job)
		want string
	}{
		{func(j *api.Job) { j.AgentID = "a2" }, "another agent"},
		{func(j *api.Job) { j.Type = "backup" }, "reads no backup"},
		{func(j *api.Job) { j.State = api.JobSucceeded }, "is SUCCEEDED"},
		{func(j *api.Job) { j.State = api.JobPending }, "is PENDING"},
		{func(j *api.Job) { j.Params = json.RawMessage(`{"engine":"mysql","source_host":"../x"}`) }, "no source backup"},
		{func(j *api.Job) {
			j.Params = json.RawMessage(`{"engine":"mysql","source_host":"db1","source_env":"qa"}`)
		}, "no source backup"},
		{func(j *api.Job) { j.Params = json.RawMessage(`{"engine":"pg","source_host":"db1"}`) }, "no source backup"},
		{func(j *api.Job) { j.Params = json.RawMessage(`{"engine":"mysql"}`) }, "no source backup"},
	} {
		j := ok
		c.mod(&j)
		if _, err := sourcePrefix(j, "a1"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", j, err, c.want)
		}
	}
}
