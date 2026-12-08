package e2e

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
)

func (e *env) agentRecord(t *testing.T, host string) api.Agent {
	t.Helper()
	as, err := e.op.ListAgents(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Hostname == host {
			return a
		}
	}
	t.Fatalf("agent %s not listed", host)
	return api.Agent{}
}

func copyDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	ents, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func TestCertRenewal(t *testing.T) {
	t.Run("old certificate works until the renewed one is used", func(t *testing.T) {
		e := startController(t)
		cfg := e.agentConfig(t, "db-r1", api.EnvDev)
		if err := client.Enroll(e.ctx, cfg); err != nil {
			t.Fatal(err)
		}
		before := e.agentRecord(t, "db-r1")
		if before.CertNotAfter.IsZero() {
			t.Fatal("cert_not_after not recorded at enrollment")
		}
		oldCfg := cfg
		oldCfg.StateDir = copyDir(t, cfg.StateDir) // a copy of the identity before renewal
		old, err := client.Load(oldCfg)
		if err != nil {
			t.Fatal(err)
		}

		c, err := client.Load(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Renew(e.ctx); err != nil {
			t.Fatal(err)
		}
		mid := e.agentRecord(t, "db-r1")
		if mid.CertSerial != before.CertSerial || mid.PendingSerial == "" {
			t.Fatalf("renewal must stay pending until used: %+v", mid)
		}
		// as if the agent crashed before using the new certificate
		if _, err := old.Heartbeat(e.ctx, api.HeartbeatRequest{}); err != nil {
			t.Fatalf("old certificate rejected while the new one is pending: %v", err)
		}
		// the renewed identity is on disk: a restarted agent uses it
		reloaded, err := client.Load(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.Certificate().SerialNumber.Cmp(c.Certificate().SerialNumber) != 0 {
			t.Fatal("renewed certificate was not persisted")
		}
		if _, err := reloaded.Heartbeat(e.ctx, api.HeartbeatRequest{}); err != nil {
			t.Fatalf("renewed certificate rejected: %v", err)
		}
		after := e.agentRecord(t, "db-r1")
		if after.CertSerial != mid.PendingSerial || after.PendingSerial != "" {
			t.Fatalf("first use did not promote the renewed certificate: %+v", after)
		}
		if _, err := old.Heartbeat(e.ctx, api.HeartbeatRequest{}); !errors.Is(err, client.ErrUnauthorized) {
			t.Fatalf("old certificate still accepted after promotion: %v", err)
		}
	})

	t.Run("running agent renews before expiry and keeps working", func(t *testing.T) {
		// 5s certificates: every check finds less than a third of the lifetime left
		e := startController(t, func(c *ctrlcfg.Config) { c.AgentCertValidity = ctrlcfg.Duration(5 * time.Second) })
		e.startAgent(t, "db-r2", api.EnvDev)
		seen := map[string]bool{}
		deadline := time.Now().Add(15 * time.Second)
		for len(seen) < 4 && time.Now().Before(deadline) {
			seen[e.agentRecord(t, "db-r2").CertSerial] = true
			time.Sleep(100 * time.Millisecond)
		}
		if len(seen) < 4 {
			t.Fatalf("only %d certificates used in 15s", len(seen))
		}
		// outlive several certificate lifetimes, then the agent must still take jobs
		time.Sleep(6 * time.Second)
		d := e.wait(t, e.job(t, "db-r2", "noop", "", nil).ID)
		if d.Job.State != api.JobSucceeded {
			t.Fatalf("job after renewals: %s %s", d.Job.State, d.Job.Message)
		}
	})
}
