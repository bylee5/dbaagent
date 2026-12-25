package e2e

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/server"
)

// The monitoring EC2's view (DESIGN 9.2): http_sd targets from the inventories and the
// controller's own metrics, behind TLS and a bearer token.
func TestPrometheusSDAndMetrics(t *testing.T) {
	e := startController(t)
	const token = "0123456789abcdef0123456789abcdef"
	pc, err := e.srv.PrometheusTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", pc)
	if err != nil {
		t.Fatal(err)
	}
	go e.srv.ServePrometheus(e.ctx, ln, token)
	base := "https://localhost:" + strings.Split(ln.Addr().String(), ":")[1]
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.ca.Pool()}}}
	get := func(path, tok string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", base+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// one agent with node_exporter installed, one without anything
	fake := &fakePkg{installed: map[string]pkgmgr.NEVRA{
		"dba-agent": build("dba-agent", "0.2.0"), "node-exporter": build("node-exporter", "1.13.1"),
	}}
	for _, h := range []struct {
		name string
		env  api.Env
		pkg  pkgmgr.Provider
	}{{"db-sd1", api.EnvProd, fake}, {"db-sd2", api.EnvDev, &fakePkg{}}} {
		cfg := e.agentConfig(t, h.name, h.env)
		ctx, cancel := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() {
			done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: h.pkg, System: &fakeSystemd{pkg: fake}})
		}()
		t.Cleanup(func() { cancel(); <-done })
	}
	inv1 := waitInventory(t, e, "db-sd1", func(i *api.Inventory) bool { return i.MetricsPort > 0 && len(i.Exporters) == 1 })
	inv2 := waitInventory(t, e, "db-sd2", func(i *api.Inventory) bool { return i.MetricsPort > 0 })

	if c, _ := get("/sd/v1/targets?type=agent", ""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c, _ := get("/sd/v1/targets?type=agent", token+"x"); c != 401 {
		t.Fatalf("wrong token: %d", c)
	}
	if c, _ := get("/sd/v1/targets?type=postgres", token); c != 400 {
		t.Fatalf("unknown type: %d", c)
	}

	sd := func(typ string) map[string]server.TargetGroup {
		t.Helper()
		c, body := get("/sd/v1/targets?type="+typ, token)
		if c != 200 {
			t.Fatalf("sd %s: %d %s", typ, c, body)
		}
		var gs []server.TargetGroup
		if err := json.Unmarshal([]byte(body), &gs); err != nil {
			t.Fatal(err)
		}
		m := map[string]server.TargetGroup{}
		for _, g := range gs {
			m[g.Labels["hostname"]] = g
		}
		return m
	}
	ag := sd("agent")
	// the address is the heartbeat's source address, not the hostname
	if g := ag["db-sd1"]; len(ag) != 2 || len(g.Targets) != 1 || g.Targets[0] != fmt.Sprintf("127.0.0.1:%d", inv1.MetricsPort) ||
		g.Labels["env"] != "prod" || g.Labels["instance"] != "db-sd1" || g.Labels["agent_id"] == "" {
		t.Fatalf("agent targets: %+v", ag)
	}
	if g := ag["db-sd2"]; g.Targets[0] != fmt.Sprintf("127.0.0.1:%d", inv2.MetricsPort) || g.Labels["env"] != "dev" {
		t.Fatalf("agent targets: %+v", ag)
	}
	if ne := sd("node_exporter"); len(ne) != 1 || ne["db-sd1"].Targets[0] != "127.0.0.1:9100" {
		t.Fatalf("node_exporter targets: %+v", ne)
	}
	if my := sd("mysqld_exporter"); len(my) != 0 {
		t.Fatalf("mysqld_exporter targets: %+v", my)
	}

	c, body := get("/metrics", token)
	if c != 200 {
		t.Fatalf("/metrics: %d", c)
	}
	for _, want := range []string{
		`dba_controller_agents{env="prod",status="online"} 1`,
		`dba_controller_agents{env="dev",status="online"} 1`,
		`dba_controller_agents{env="stg",status="offline"} 0`,
		`dba_controller_jobs{state="RUNNING"} 0`,
		`dba_controller_info{version=`,
		`dba_controller_store_up 1`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
}
