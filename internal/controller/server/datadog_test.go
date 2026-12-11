package server

import (
	"encoding/json"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

func TestDatadogJob(t *testing.T) {
	params := func(x string) json.RawMessage { b, _ := json.Marshal(api.ExporterParams{Exporter: x}); return b }
	ok := api.Job{ID: "j", AgentID: "a1", Type: policy.JobExporterInstall, State: api.JobRunning, Params: params("datadog-agent")}
	if err := datadogJob(ok, "a1"); err != nil {
		t.Fatalf("running install: %v", err)
	}
	upd := ok
	upd.Type, upd.State = policy.JobExporterUpdate, api.JobPostcheck
	if err := datadogJob(upd, "a1"); err != nil {
		t.Fatalf("update in postcheck: %v", err)
	}
	for name, j := range map[string]api.Job{
		"other agent":   ok,
		"node_exporter": {ID: "j", AgentID: "a1", Type: policy.JobExporterInstall, State: api.JobRunning, Params: params("node_exporter")},
		"service job":   {ID: "j", AgentID: "a1", Type: policy.JobService, State: api.JobRunning, Params: params("datadog-agent")},
		"not running":   {ID: "j", AgentID: "a1", Type: policy.JobExporterInstall, State: api.JobPending, Params: params("datadog-agent")},
		"done":          {ID: "j", AgentID: "a1", Type: policy.JobExporterInstall, State: api.JobSucceeded, Params: params("datadog-agent")},
	} {
		agent := "a1"
		if name == "other agent" {
			agent = "a2"
		}
		if err := datadogJob(j, agent); err == nil {
			t.Errorf("%s: allowed", name)
		}
	}
}
