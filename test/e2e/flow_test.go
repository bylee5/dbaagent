// Package e2e runs a real controller (mTLS listener + operator socket) and a real agent
// in one process and drives them through the operator API, exactly as dbactl does.
package e2e

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/client"
	agentcfg "github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/server"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/opclient"
)

type env struct {
	op       *opclient.Client
	url      string
	ctx      context.Context
	cancel   context.CancelFunc
	store    store.Store
	stateDir string
	cfg      ctrlcfg.Config
	alerts   *recorder
	srv      *server.Server
	ca       *pki.CA
}

func logger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// startController starts a controller on 127.0.0.1 and returns an operator client.
func startController(t *testing.T, opts ...func(*ctrlcfg.Config)) *env {
	t.Helper()
	dir := t.TempDir()
	// unix socket paths are limited to ~108 bytes; keep it short
	sockDir, err := os.MkdirTemp("", "dbac")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg := ctrlcfg.Default()
	cfg.ServerNames = []string{"localhost", "127.0.0.1"}
	cfg.StateDir = filepath.Join(dir, "ctrl")
	cfg.MasterKeyFile = filepath.Join(dir, "ctrl", "master.key")
	cfg.Store.Type = "memory" // the store is passed in; this only keeps mysql.cnf out of key backups
	cfg.OperatorSocket = filepath.Join(sockDir, "api.sock")
	cfg.OperatorGroup = ""
	cfg.InsecureDevOperator = "tester" // used on non-Linux; Linux uses SO_PEERCRED → me.Username
	cfg.Admins = []string{"tester", me.Username}
	for _, o := range opts {
		o(&cfg)
	}

	ca, err := pki.LoadOrCreate(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	st := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	v, err := server.OpenVault(ctx, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(ctx, cfg, st, ca, v, logger())
	if err != nil {
		t.Fatal(err)
	}
	alerts := &recorder{}
	srv.SetNotifier(alerts)
	srv.SetConfNotifyWindow(0) // each conf change at once; batching has its own test
	tlsCfg, err := srv.AgentTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	agentLn, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	opLn, err := srv.ListenOperator()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, agentLn, opLn); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	port := agentLn.Addr().(*net.TCPAddr).Port
	return &env{
		op: opclient.New(cfg.OperatorSocket), url: "https://localhost:" + strconv.Itoa(port),
		ctx: ctx, cancel: cancel, store: st, stateDir: dir, cfg: cfg, alerts: alerts, srv: srv, ca: ca,
	}
}

func (e *env) agentConfig(t *testing.T, host string, envName api.Env) agentcfg.Config {
	t.Helper()
	tok, err := e.op.CreateToken(e.ctx, api.CreateTokenRequest{Hostname: host, Env: envName, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	c := agentcfg.Default()
	c.ControllerURL, c.Env, c.Hostname = e.url, envName, host
	c.BootstrapToken, c.CAFingerprint = tok.Token, tok.CAFingerprint
	c.StateDir = filepath.Join(e.stateDir, "agent-"+host)
	c.HeartbeatInterval, c.PollWait, c.CertRenewCheck = 200*time.Millisecond, 2*time.Second, 300*time.Millisecond
	c.MetricsListen = "127.0.0.1:0" // many agents per test process
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

// startAgent enrolls and runs an agent until the test ends.
func (e *env) startAgent(t *testing.T, host string, envName api.Env) {
	t.Helper()
	e.startAgentWith(t, host, envName, nil)
}

// startAgentWith runs the agent with pkg as its package manager (nil: the default).
func (e *env) startAgentWith(t *testing.T, host string, envName api.Env, pkg pkgmgr.Provider) {
	t.Helper()
	cfg := e.agentConfig(t, host, envName)
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger().With("host", host), agent.Options{GOOS: "linux", Packages: pkg})
	}()
	t.Cleanup(func() { cancel(); <-done })

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		as, err := e.op.ListAgents(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range as {
			if a.Hostname == host && !a.LastSeen.IsZero() {
				return
			}
		}
		select {
		case err := <-done:
			t.Fatalf("agent exited: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("agent %s never sent a heartbeat", host)
}

func (e *env) job(t *testing.T, host, typ, params string, mod func(*api.CreateJobRequest)) api.Job {
	t.Helper()
	req := api.CreateJobRequest{Hostname: host, Type: typ}
	if params != "" {
		req.Params = json.RawMessage(params)
	}
	if mod != nil {
		mod(&req)
	}
	j, err := e.op.CreateJob(e.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func (e *env) wait(t *testing.T, id string) api.JobDetail {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	d, err := e.op.WaitJob(ctx, id, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("waiting for %s: %v (last state %s)", id, err, d.Job.State)
	}
	return d
}

func states(d api.JobDetail) []api.JobState {
	var s []api.JobState
	for _, e := range d.Events {
		if e.State != "" {
			s = append(s, e.State)
		}
	}
	return s
}

func TestJobLifecycle(t *testing.T) {
	e := startController(t)
	e.startAgent(t, "db-dev-01", api.EnvDev)

	t.Run("success goes through every phase", func(t *testing.T) {
		d := e.wait(t, e.job(t, "db-dev-01", "noop", `{"sleep":"400ms"}`, nil).ID)
		if d.Job.State != api.JobSucceeded {
			t.Fatalf("state %s: %s", d.Job.State, d.Job.Message)
		}
		want := []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded}
		if got := states(d); !equal(got, want) {
			t.Fatalf("transitions %v, want %v", got, want)
		}
		if !strings.Contains(string(d.Job.Result), "slept") {
			t.Fatalf("result not stored: %s", d.Job.Result)
		}
	})

	t.Run("failure is reported with its reason", func(t *testing.T) {
		d := e.wait(t, e.job(t, "db-dev-01", "noop", `{"fail":"run"}`, nil).ID)
		if d.Job.State != api.JobFailed || !strings.Contains(d.Job.Message, "requested failure") {
			t.Fatalf("got %s %q", d.Job.State, d.Job.Message)
		}
	})

	t.Run("unsupported job type fails on the agent", func(t *testing.T) {
		d := e.wait(t, e.job(t, "db-dev-01", "backup", `{"note":"e2e"}`, nil).ID)
		if d.Job.State != api.JobFailed || !strings.Contains(d.Job.Message, "not supported") {
			t.Fatalf("got %s %q", d.Job.State, d.Job.Message)
		}
	})

	t.Run("scheduled job waits for not_before", func(t *testing.T) {
		nb := time.Now().Add(1500 * time.Millisecond)
		j := e.job(t, "db-dev-01", "noop", ``, func(r *api.CreateJobRequest) { r.NotBefore = &nb })
		time.Sleep(500 * time.Millisecond)
		if d, _ := e.op.GetJob(e.ctx, j.ID); d.Job.State != api.JobPending {
			t.Fatalf("started early: %s", d.Job.State)
		}
		d := e.wait(t, j.ID)
		if d.Job.State != api.JobSucceeded || d.Job.StartedAt.Before(nb) {
			t.Fatalf("state %s, started %v, not_before %v", d.Job.State, d.Job.StartedAt, nb)
		}
	})

	t.Run("job past not_after expires", func(t *testing.T) {
		past := time.Now().Add(-time.Minute) // the window closed before the agent could pick it up
		j := e.job(t, "db-dev-01", "noop", ``, func(r *api.CreateJobRequest) { r.NotAfter = &past })
		d := e.wait(t, j.ID)
		if d.Job.State != api.JobExpired {
			t.Fatalf("got %s", d.Job.State)
		}
	})

	t.Run("pending job can be canceled", func(t *testing.T) {
		nb := time.Now().Add(time.Hour)
		j := e.job(t, "db-dev-01", "noop", ``, func(r *api.CreateJobRequest) { r.NotBefore = &nb })
		c, err := e.op.CancelJob(e.ctx, j.ID)
		if err != nil || c.State != api.JobCanceled {
			t.Fatalf("cancel: %v %s", err, c.State)
		}
		if _, err := e.op.CancelJob(e.ctx, j.ID); !isStatus(err, 409) {
			t.Fatalf("second cancel: %v", err)
		}
	})

	t.Run("dangerous job needs confirm", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-dev-01", Type: "restore", Params: json.RawMessage(`{"mode":"in-place"}`)})
		if !isStatus(err, 428) {
			t.Fatalf("expected 428, got %v", err)
		}
	})

	t.Run("dev backup into prod is forbidden", func(t *testing.T) {
		e.startAgent(t, "db-prod-01", api.EnvProd)
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{
			Hostname: "db-prod-01", Type: "restore", Confirm: "db-prod-01",
			Params: json.RawMessage(`{"mode":"new-host","source_env":"dev"}`),
		})
		if !isStatus(err, 403) {
			t.Fatalf("expected 403, got %v", err)
		}
	})

	t.Run("prod install without confirm is refused", func(t *testing.T) {
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-prod-01", Type: "install"})
		if !isStatus(err, 428) {
			t.Fatalf("expected 428, got %v", err)
		}
	})
}

func TestEnrollment(t *testing.T) {
	e := startController(t)

	t.Run("token bound to another env is rejected and burned", func(t *testing.T) {
		cfg := e.agentConfig(t, "db-x", api.EnvProd)
		cfg.Env = api.EnvDev
		if err := client.Enroll(e.ctx, cfg); err == nil || !strings.Contains(err.Error(), "bound to another") {
			t.Fatalf("expected binding error, got %v", err)
		}
		cfg.Env = api.EnvProd
		if err := client.Enroll(e.ctx, cfg); err == nil || !strings.Contains(err.Error(), "already used") {
			t.Fatalf("burned token accepted: %v", err)
		}
	})

	t.Run("wrong CA fingerprint never sends the token", func(t *testing.T) {
		cfg := e.agentConfig(t, "db-y", api.EnvDev)
		cfg.CAFingerprint = strings.Repeat("ab", 32)
		if err := client.Enroll(e.ctx, cfg); err == nil || !strings.Contains(err.Error(), "ca_fingerprint") {
			t.Fatalf("expected pin failure, got %v", err)
		}
		// the token must still be usable: it was never sent
		cfg2 := cfg
		cfg2.CAFingerprint = e.fingerprint(t)
		if err := client.Enroll(e.ctx, cfg2); err != nil {
			t.Fatalf("token was consumed by a failed pin: %v", err)
		}
	})

	t.Run("re-enrollment supersedes the old certificate", func(t *testing.T) {
		cfg := e.agentConfig(t, "db-z", api.EnvDev)
		if err := client.Enroll(e.ctx, cfg); err != nil {
			t.Fatal(err)
		}
		old, err := client.Load(cfg)
		if err != nil {
			t.Fatal(err)
		}
		cfg2 := e.agentConfig(t, "db-z", api.EnvDev)
		cfg2.StateDir += "-2"
		if err := client.Enroll(e.ctx, cfg2); err != nil {
			t.Fatal(err)
		}
		if _, err := old.Heartbeat(e.ctx, api.HeartbeatRequest{}); !errors.Is(err, client.ErrUnauthorized) {
			t.Fatalf("old certificate still accepted: %v", err)
		}
		fresh, _ := client.Load(cfg2)
		if fresh.AgentID != old.AgentID {
			t.Fatalf("agent ID changed on re-enrollment: %s -> %s", old.AgentID, fresh.AgentID)
		}
		if _, err := fresh.Heartbeat(e.ctx, api.HeartbeatRequest{}); err != nil {
			t.Fatalf("new certificate rejected: %v", err)
		}
	})

	t.Run("running agent stops when its certificate is superseded", func(t *testing.T) {
		cfg := e.agentConfig(t, "db-s", api.EnvDev)
		done := make(chan error, 1)
		go func() { done <- agent.RunWith(e.ctx, cfg, logger(), agent.Options{GOOS: "linux"}) }()
		waitFor(t, func() bool { return client.Enrolled(cfg.StateDir) })
		cfg2 := e.agentConfig(t, "db-s", api.EnvDev)
		cfg2.StateDir += "-2"
		if err := client.Enroll(e.ctx, cfg2); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, client.ErrUnauthorized) {
				t.Fatalf("want ErrUnauthorized, got %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("agent kept running with a superseded certificate")
		}
	})

	t.Run("refused token ends Run; unreachable controller is retried", func(t *testing.T) {
		cfg := e.agentConfig(t, "db-r", api.EnvDev)
		cfg.Env = api.EnvStg // binding mismatch: refused and burned
		if err := agent.RunWith(e.ctx, cfg, logger(), agent.Options{GOOS: "linux"}); !errors.Is(err, client.ErrEnrollRejected) {
			t.Fatalf("want ErrEnrollRejected, got %v", err)
		}

		cfg = e.agentConfig(t, "db-u", api.EnvDev)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cfg.ControllerURL = "https://" + ln.Addr().String() // nothing answers once closed
		ln.Close()
		ctx, cancel := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() { done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux"}) }()
		select {
		case err := <-done:
			t.Fatalf("agent gave up on an unreachable controller: %v", err)
		case <-time.After(2 * time.Second):
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	})
}

func (e *env) fingerprint(t *testing.T) string {
	t.Helper()
	tok, err := e.op.CreateToken(e.ctx, api.CreateTokenRequest{Hostname: "fp", Env: api.EnvDev})
	if err != nil {
		t.Fatal(err)
	}
	return tok.CAFingerprint
}

func isStatus(err error, code int) bool {
	var e *opclient.Error
	return errors.As(err, &e) && e.Status == code
}

func equal(a, b []api.JobState) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// newStore returns the MySQL store on a throwaway database when DBA_TEST_MYSQL_DSN is set
// (e.g. root:testpw@tcp(127.0.0.1:33306)/), otherwise the in-memory store.
func newStore(t *testing.T) store.Store {
	t.Helper()
	dsn := os.Getenv("DBA_TEST_MYSQL_DSN")
	if dsn == "" {
		return store.NewMem()
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("e2e_%d", time.Now().UnixNano())
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + name); admin.Close() })
	cfg.DBName, cfg.ParseTime, cfg.Loc, cfg.ClientFoundRows = name, true, time.UTC, true
	m, err := store.OpenMySQL(context.Background(), cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	t.Logf("using MySQL store %s", name)
	return m
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
