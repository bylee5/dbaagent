package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

func TestExporterInventoryMetrics(t *testing.T) {
	e := startController(t)
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"node-exporter1": {build("node-exporter", "1.12.0"), build("node-exporter", "1.13.1")},
		},
		installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.2.0")},
	}
	sys := &fakeSystemd{pkg: fake}
	var probes atomic.Int32
	cfg := e.agentConfig(t, "db-exp", api.EnvProd)
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger(), agent.Options{Packages: fake, System: sys,
			Probe: func(_ context.Context, port int) error {
				probes.Add(1)
				if port != 9100 {
					return fmt.Errorf("probed %d", port)
				}
				return nil
			}})
	}()
	t.Cleanup(func() { cancel(); <-done })

	// the first inventory: dba-agent installed, no exporter, metrics port known
	inv := waitInventory(t, e, "db-exp", func(i *api.Inventory) bool { return i.MetricsPort > 0 })
	if len(inv.Packages) != 1 || inv.Packages[0].Name != "dba-agent" || len(inv.Exporters) != 0 {
		t.Fatalf("first inventory: %+v", inv)
	}

	// prod: package changes need confirm
	job := func(typ, params, confirm string) api.Job {
		t.Helper()
		j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-exp", Type: typ, Params: json.RawMessage(params), Confirm: confirm})
		if err != nil {
			t.Fatal(err)
		}
		return waitJob(t, e, j.ID).Job
	}
	if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-exp", Type: "exporter_install",
		Params: json.RawMessage(`{"exporter":"node_exporter"}`)}); !isStatus(err, 428) {
		t.Fatalf("prod without confirm: %v", err)
	}
	if j := job("exporter_update", `{"exporter":"node_exporter"}`, "db-exp"); j.State != api.JobFailed || !strings.Contains(j.Message, "use exporter_install") {
		t.Fatalf("update before install: %s %s", j.State, j.Message)
	}
	if j := job("exporter_install", `{"exporter":"mysqld_exporter"}`, "db-exp"); j.State != api.JobFailed || !strings.Contains(j.Message, "engine install job") {
		t.Fatalf("mysqld_exporter: %s %s", j.State, j.Message)
	}
	result := func(j api.Job) (r api.ExporterResult) {
		_ = json.Unmarshal(j.Result, &r)
		return r
	}
	j := job("exporter_install", `{"exporter":"node_exporter","version":"1.12.0"}`, "db-exp")
	if r := result(j); j.State != api.JobSucceeded || r.To != "2:1.12.0-1.DBA" || !r.Changed || !sys.enabled["node_exporter.service"] || probes.Load() == 0 {
		t.Fatalf("install: %s %s %s", j.State, j.Message, j.Result)
	}
	j = job("exporter_update", `{"exporter":"node_exporter"}`, "db-exp")
	if r := result(j); j.State != api.JobSucceeded || r.From != "2:1.12.0-1.DBA" || r.To != "2:1.13.1-1.DBA" || !r.Changed {
		t.Fatalf("update: %s %s %s", j.State, j.Message, j.Result)
	}

	// the inventory follows the jobs
	inv = waitInventory(t, e, "db-exp", func(i *api.Inventory) bool {
		return len(i.Exporters) == 1 && i.Exporters[0].EVR == "2:1.13.1-1.DBA"
	})
	if x := inv.Exporters[0]; x.Name != "node_exporter" || x.Port != 9100 || !x.Active || !x.Enabled {
		t.Fatalf("exporter: %+v", x)
	}

	// /metrics: job counters, connection, identity
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", inv.MetricsPort))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{
		`dba_job_total{state="SUCCEEDED",type="exporter_install"} 1`,
		`dba_job_total{state="FAILED",type="exporter_update"} 1`,
		`dba_agent_controller_connected 1`,
		`dba_agent_info{env="prod",hostname="db-exp",version=`,
		`dba_agent_cert_expiry_timestamp_seconds `,
		`process_resident_memory_bytes`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
}

func waitInventory(t *testing.T, e *env, host string, ok func(*api.Inventory) bool) api.Inventory {
	t.Helper()
	var last *api.Inventory
	for i := 0; i < 200; i++ {
		as, err := e.op.ListAgents(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range as {
			if a.Hostname == host && a.Inventory != nil {
				last = a.Inventory
				if ok(a.Inventory) {
					return *a.Inventory
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("inventory of %s never matched; last %+v", host, last)
	return api.Inventory{}
}
