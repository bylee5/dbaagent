package e2e

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/client"
	agentcfg "github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// recorder is the controller's notifier in tests.
type recorder struct {
	mu     sync.Mutex
	events []notify.Event
}

func (r *recorder) Notify(e notify.Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

// wait returns the first event containing substr.
func (r *recorder) wait(t *testing.T, substr string) notify.Event {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for _, e := range r.events {
			if strings.Contains(e.Text, substr) {
				r.mu.Unlock()
				return e
			}
		}
		r.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no alert containing %q", substr)
	return notify.Event{}
}

func (r *recorder) count(substr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.events {
		if strings.Contains(e.Text, substr) {
			n++
		}
	}
	return n
}

// runAgent runs an agent until the returned stop is called.
func runAgent(t *testing.T, ctx context.Context, cfg agentcfg.Config) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux"}) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func TestAlerts(t *testing.T) {
	e := startController(t, func(c *ctrlcfg.Config) {
		c.OfflineAfter = ctrlcfg.Duration(time.Second)
		c.MonitorInterval = ctrlcfg.Duration(100 * time.Millisecond)
	})
	cfg := e.agentConfig(t, "db-al1", api.EnvProd)
	stop := runAgent(t, e.ctx, cfg)
	waitFor(t, func() bool {
		as, _ := e.op.ListAgents(e.ctx)
		for _, a := range as {
			if a.Hostname == "db-al1" && !a.LastSeen.IsZero() {
				return true
			}
		}
		return false
	})

	t.Run("failed job", func(t *testing.T) {
		at := time.Now().Add(-time.Second)
		e.wait(t, e.job(t, "db-al1", "noop", `{"fail":"run"}`, func(r *api.CreateJobRequest) { r.NotBefore = &at }).ID)
		ev := e.alerts.wait(t, "실행이 실패했습니다.\n서버: db-al1")
		if ev.Env != api.EnvProd || ev.Severity != notify.Critical {
			t.Fatalf("prod failure must be critical in the prod channel: %+v", ev)
		}
		// the alert log has the same alert (DESIGN 9.6)
		as, err := e.op.ListAlerts(e.ctx, opclient.AlertQuery{Env: "prod", Text: "실행이 실패했습니다.\n서버: db-al1"})
		if err != nil || len(as) != 1 || as[0].ID != ev.ID || as[0].Severity != string(notify.Critical) || as[0].Status != notify.StatusQueued {
			t.Fatalf("alert log: %+v %v", as, err)
		}
	})

	t.Run("secret read", func(t *testing.T) {
		c, err := client.Load(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.PutSecret(e.ctx, "mysql.root", "pw"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.op.ReadSecret(e.ctx, "db-al1", "mysql.root", 0); err != nil {
			t.Fatal(err)
		}
		e.alerts.wait(t, "비밀: db-al1/mysql.root")
	})

	t.Run("offline, expired job, back online", func(t *testing.T) {
		stop()
		e.alerts.wait(t, "agent 연결이 끊겼습니다.\n서버: db-al1")
		if a := e.agentRecord(t, "db-al1"); a.OfflineSince == nil {
			t.Fatal("offline_since not set")
		}
		time.Sleep(500 * time.Millisecond) // more monitor ticks: still one alert
		if n := e.alerts.count("agent 연결이 끊겼습니다"); n != 1 {
			t.Fatalf("%d offline alerts", n)
		}

		na := time.Now().Add(300 * time.Millisecond)
		j := e.job(t, "db-al1", "noop", "", func(r *api.CreateJobRequest) { r.NotAfter = &na; r.Confirm = "db-al1" })
		e.alerts.wait(t, "서버: db-al1\n실행: "+j.ID+" (noop)")
		if got, _ := e.op.GetJob(e.ctx, j.ID); got.Job.State != api.JobExpired {
			t.Fatalf("job %s", got.Job.State)
		}

		runAgent(t, e.ctx, cfg) // same identity: no token needed
		e.alerts.wait(t, "agent가 다시 연결됐습니다.\n서버: db-al1")
		if a := e.agentRecord(t, "db-al1"); a.OfflineSince != nil {
			t.Fatal("offline_since not cleared")
		}
	})
}
