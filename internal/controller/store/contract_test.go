package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/bylee5/dbaagent/internal/api"
)

// Every Store implementation must pass the same contract.
// MySQL runs only when DBA_TEST_MYSQL_DSN is set, e.g.
//
//	DBA_TEST_MYSQL_DSN='root:testpw@tcp(127.0.0.1:33306)/'
func implementations(t *testing.T) map[string]func(t *testing.T) Store {
	impls := map[string]func(t *testing.T) Store{
		"mem": func(*testing.T) Store { return NewMem() },
	}
	if dsn := os.Getenv("DBA_TEST_MYSQL_DSN"); dsn != "" {
		impls["mysql"] = func(t *testing.T) Store { return newTestMySQL(t, dsn) }
	} else {
		t.Log("DBA_TEST_MYSQL_DSN not set: MySQL store not tested")
	}
	return impls
}

// newTestMySQL creates a throwaway database, migrates it and drops it after the test.
func newTestMySQL(t *testing.T, rootDSN string) *MySQL {
	t.Helper()
	cfg, err := mysql.ParseDSN(rootDSN)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := "dbt_" + hex.EncodeToString(b)
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + name); admin.Close() })

	cfg.DBName, cfg.ParseTime, cfg.Loc, cfg.ClientFoundRows = name, true, time.UTC, true
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	m, err := OpenMySQL(context.Background(), cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	// a second open must find nothing to migrate
	m2, err := OpenMySQL(context.Background(), cfg.FormatDSN())
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	m2.Close()
	return m
}

func forEach(t *testing.T, fn func(t *testing.T, s Store)) {
	for name, mk := range implementations(t) {
		t.Run(name, func(t *testing.T) { fn(t, mk(t)) })
	}
}

var (
	ctx = context.Background()
	t0  = time.Date(2026, 12, 8, 3, 0, 0, 123456000, time.UTC)
)

func mustAgent(t *testing.T, s Store, id, host string) api.Agent {
	t.Helper()
	a := api.Agent{ID: id, Hostname: host, Env: api.EnvDev, CertSerial: "s-" + id, EnrolledAt: t0}
	if err := s.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	return a
}

func mustJob(t *testing.T, s Store, id, agentID string, created time.Time, mod func(*api.Job)) api.Job {
	t.Helper()
	j := api.Job{ID: id, Type: "noop", AgentID: agentID, Hostname: "h", Env: api.EnvDev,
		State: api.JobPending, CreatedBy: "tester", CreatedAt: created}
	if mod != nil {
		mod(&j)
	}
	if err := s.CreateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestContractTokens(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		tok := EnrollToken{Hash: "h1", Hostname: "db1", Env: api.EnvProd, CreatedBy: "ben", CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)}
		if err := s.CreateEnrollToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateEnrollToken(ctx, tok); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate token: %v", err)
		}
		if _, err := s.ConsumeEnrollToken(ctx, "nope", t0); !errors.Is(err, ErrTokenInval) {
			t.Fatalf("unknown token: %v", err)
		}
		if _, err := s.ConsumeEnrollToken(ctx, "h1", t0.Add(2*time.Hour)); !errors.Is(err, ErrTokenInval) {
			t.Fatalf("expired token: %v", err)
		}
		got, err := s.ConsumeEnrollToken(ctx, "h1", t0.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if got.Hostname != "db1" || got.Env != api.EnvProd || got.CreatedBy != "ben" || got.UsedAt == nil {
			t.Fatalf("%+v", got)
		}
		if _, err := s.ConsumeEnrollToken(ctx, "h1", t0.Add(2*time.Minute)); !errors.Is(err, ErrTokenInval) {
			t.Fatalf("token reused: %v", err)
		}
	})
}

func TestContractTokenRace(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		_ = s.CreateEnrollToken(ctx, EnrollToken{Hash: "race", Hostname: "x", Env: api.EnvDev, CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)})
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.ConsumeEnrollToken(ctx, "race", t0); err == nil {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("token consumed %d times", wins)
		}
	})
}

func TestContractAgents(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a2", "db-b")
		a := mustAgent(t, s, "a1", "db-a")
		if err := s.UpsertAgent(ctx, api.Agent{ID: "a3", Hostname: "db-a", Env: api.EnvDev, CertSerial: "x", EnrolledAt: t0}); !errors.Is(err, ErrConflict) {
			t.Fatalf("hostname taken by another id: %v", err)
		}
		a.CertSerial, a.Env = "new", api.EnvStg
		if err := s.UpsertAgent(ctx, a); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetAgentByHostname(ctx, "db-a")
		if err != nil || got.CertSerial != "new" || got.Env != api.EnvStg || !got.EnrolledAt.Equal(t0.Truncate(time.Microsecond)) {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := s.TouchAgent(ctx, "a1", api.HeartbeatRequest{AgentVersion: "1.0", OS: "linux", Arch: "amd64"}, t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TouchAgent(ctx, "ghost", api.HeartbeatRequest{}, t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("touch unknown: %v", err)
		}
		got, _ = s.GetAgent(ctx, "a1")
		if got.AgentVersion != "1.0" || got.OS != "linux" || !got.LastSeen.Equal(t0.Add(time.Minute).Truncate(time.Microsecond)) {
			t.Fatalf("%+v", got)
		}
		if _, err := s.GetAgent(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("get unknown: %v", err)
		}
		list, _ := s.ListAgents(ctx)
		if len(list) != 2 || list[0].Hostname != "db-a" || list[1].Hostname != "db-b" {
			t.Fatalf("list %+v", list)
		}
	})
}

func TestContractJobs(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db1")
		mustAgent(t, s, "a2", "db2")

		if j, err := s.ClaimNextJob(ctx, "a1", t0); err != nil || j != nil {
			t.Fatalf("empty claim: %v %v", j, err)
		}
		mustJob(t, s, "j1", "a1", t0, func(j *api.Job) { j.Params = json.RawMessage(`{"sleep":"1s"}`) })
		mustJob(t, s, "j2", "a1", t0.Add(time.Second), nil)
		later := t0.Add(time.Hour)
		mustJob(t, s, "j3", "a1", t0.Add(-time.Hour), func(j *api.Job) { j.NotBefore = &later })
		closed := t0.Add(-time.Minute)
		mustJob(t, s, "j4", "a1", t0.Add(-2*time.Hour), func(j *api.Job) { j.NotAfter = &closed })
		mustJob(t, s, "j5", "a2", t0.Add(-3*time.Hour), nil)
		dup := api.Job{ID: "j1", Type: "noop", AgentID: "a1", Hostname: "h", Env: api.EnvDev, State: api.JobPending, CreatedBy: "x", CreatedAt: t0}
		if err := s.CreateJob(ctx, dup); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate job: %v", err)
		}
		orphan := dup
		orphan.ID, orphan.AgentID = "jx", "ghost"
		if err := s.CreateJob(ctx, orphan); !errors.Is(err, ErrNotFound) {
			t.Fatalf("job for unknown agent: %v", err)
		}

		// oldest due job first; j3 is not due, j4 expires, j5 belongs to another agent
		j, err := s.ClaimNextJob(ctx, "a1", t0)
		if err != nil || j == nil || j.ID != "j1" || j.State != api.JobAccepted || j.StartedAt == nil || string(j.Params) != `{"sleep": "1s"}` && string(j.Params) != `{"sleep":"1s"}` {
			t.Fatalf("claim 1: %+v %v", j, err)
		}
		if j4, _ := s.GetJob(ctx, "j4"); j4.State != api.JobExpired || j4.FinishedAt == nil {
			t.Fatalf("j4 not expired: %+v", j4)
		}
		if j, _ := s.ClaimNextJob(ctx, "a1", t0); j == nil || j.ID != "j2" {
			t.Fatalf("claim 2: %+v", j)
		}
		if j, _ := s.ClaimNextJob(ctx, "a1", t0); j != nil {
			t.Fatalf("claimed a job that is not due: %+v", j)
		}
		if j, _ := s.ClaimNextJob(ctx, "a1", later); j == nil || j.ID != "j3" {
			t.Fatalf("claim at not_before: %+v", j)
		}

		// transitions
		if _, err := s.UpdateJob(ctx, "j1", JobUpdate{From: api.JobPending, To: api.JobPrecheck, Time: t0}); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale From accepted: %v", err)
		}
		if _, err := s.UpdateJob(ctx, "j1", JobUpdate{From: api.JobAccepted, To: api.JobSucceeded, Time: t0}); !errors.Is(err, ErrConflict) {
			t.Fatalf("skipping phases accepted: %v", err)
		}
		for _, st := range []api.JobState{api.JobPrecheck, api.JobRunning, api.JobPostcheck} {
			prev, _ := s.GetJob(ctx, "j1")
			if _, err := s.UpdateJob(ctx, "j1", JobUpdate{From: prev.State, To: st, Time: t0}); err != nil {
				t.Fatalf("-> %s: %v", st, err)
			}
		}
		done, err := s.UpdateJob(ctx, "j1", JobUpdate{From: api.JobPostcheck, To: api.JobSucceeded, Message: "ok", Result: json.RawMessage(`{"n":1}`), Time: t0.Add(time.Minute)})
		if err != nil || done.State != api.JobSucceeded || done.FinishedAt == nil || done.Message != "ok" {
			t.Fatalf("finish: %+v %v", done, err)
		}
		got, _ := s.GetJob(ctx, "j1")
		if got.State != api.JobSucceeded || len(got.Result) == 0 || got.FinishedAt == nil {
			t.Fatalf("persisted: %+v", got)
		}
		if _, err := s.UpdateJob(ctx, "nope", JobUpdate{From: api.JobPending, To: api.JobCanceled}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update unknown: %v", err)
		}

		// listing: newest first, filters, limit
		all, _ := s.ListJobs(ctx, JobFilter{})
		if len(all) != 5 || all[0].ID != "j2" || all[4].ID != "j5" {
			ids := []string{}
			for _, j := range all {
				ids = append(ids, j.ID)
			}
			t.Fatalf("order %v", ids)
		}
		if l, _ := s.ListJobs(ctx, JobFilter{AgentID: "a2"}); len(l) != 1 || l[0].ID != "j5" {
			t.Fatalf("agent filter %+v", l)
		}
		if l, _ := s.ListJobs(ctx, JobFilter{State: api.JobExpired}); len(l) != 1 || l[0].ID != "j4" {
			t.Fatalf("state filter %+v", l)
		}
		if l, _ := s.ListJobs(ctx, JobFilter{Limit: 2}); len(l) != 2 {
			t.Fatalf("limit %d", len(l))
		}
	})
}

func TestContractConcurrentClaim(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db1")
		const n = 10
		for i := range n {
			mustJob(t, s, "j"+string(rune('a'+i)), "a1", t0.Add(time.Duration(i)*time.Second), nil)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		seen := map[string]int{}
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					j, err := s.ClaimNextJob(ctx, "a1", t0.Add(time.Hour))
					if err != nil {
						t.Error(err)
						return
					}
					if j == nil {
						return
					}
					mu.Lock()
					seen[j.ID]++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if len(seen) != n {
			t.Fatalf("claimed %d distinct jobs, want %d", len(seen), n)
		}
		for id, c := range seen {
			if c != 1 {
				t.Fatalf("job %s handed out %d times", id, c)
			}
		}
	})
}

func TestContractEventsRolesAudit(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db1")
		mustJob(t, s, "j1", "a1", t0, nil)
		for i, st := range []api.JobState{api.JobPrecheck, "", api.JobRunning} {
			if err := s.AppendJobEvent(ctx, "j1", api.JobEvent{State: st, Message: "m", Progress: float64(i) / 2, Time: t0.Add(time.Duration(i) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.AppendJobEvent(ctx, "ghost", api.JobEvent{Time: t0}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("event for unknown job: %v", err)
		}
		ev, err := s.ListJobEvents(ctx, "j1")
		if err != nil || len(ev) != 3 || ev[0].State != api.JobPrecheck || ev[1].State != "" || ev[2].Progress != 1 {
			t.Fatalf("events %+v %v", ev, err)
		}

		if r, _ := s.ListUserRoles(ctx, "ben"); len(r) != 0 {
			t.Fatalf("roles before grant: %+v", r)
		}
		for _, r := range []api.UserRole{
			{User: "ben", Env: api.EnvProd, Role: api.RoleViewer},
			{User: "ben", Env: api.EnvDev, Role: api.RoleOperator},
			{User: "ben", Env: api.EnvProd, Role: api.RoleAdmin}, // overwrite
		} {
			if err := s.SetUserRole(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		r, _ := s.ListUserRoles(ctx, "ben")
		if len(r) != 2 || r[0].Env != api.EnvDev || r[1].Env != api.EnvProd || r[1].Role != api.RoleAdmin {
			t.Fatalf("roles %+v", r)
		}

		if err := s.AppendAudit(ctx, AuditEntry{Time: t0, Actor: "ben", Action: "job.create", Target: "j1", Env: api.EnvDev, Params: json.RawMessage(`{"a":1}`)}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendAudit(ctx, AuditEntry{Time: t0, Actor: "ben", Action: "x"}); err != nil {
			t.Fatalf("audit without params/env: %v", err)
		}
	})
}

func TestContractCertRenewal(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		a := mustAgent(t, s, "a1", "db-a") // CertSerial "s-a1"
		exp := t0.Add(90 * 24 * time.Hour)
		if err := s.SetPendingCert(ctx, "a1", "stale", "p1", exp); !errors.Is(err, ErrConflict) {
			t.Fatalf("renewal with a non-current serial: %v", err)
		}
		if err := s.SetPendingCert(ctx, "ghost", "x", "p1", exp); !errors.Is(err, ErrNotFound) {
			t.Fatalf("renewal of unknown agent: %v", err)
		}
		// a retried renewal replaces the earlier pending certificate
		for _, p := range []string{"p1", "p2"} {
			if err := s.SetPendingCert(ctx, "a1", a.CertSerial, p, exp); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := s.GetAgent(ctx, "a1")
		if got.CertSerial != a.CertSerial || got.PendingSerial != "p2" {
			t.Fatalf("pending not recorded: %+v", got)
		}
		for _, bad := range []string{"p1", ""} {
			if err := s.PromoteCert(ctx, "a1", bad); !errors.Is(err, ErrConflict) {
				t.Fatalf("promote %q: %v", bad, err)
			}
		}
		if err := s.PromoteCert(ctx, "a1", "p2"); err != nil {
			t.Fatal(err)
		}
		got, _ = s.GetAgent(ctx, "a1")
		if got.CertSerial != "p2" || got.PendingSerial != "" || !got.CertNotAfter.Equal(exp.Truncate(time.Microsecond)) {
			t.Fatalf("not promoted: %+v", got)
		}
		if err := s.PromoteCert(ctx, "a1", "p2"); !errors.Is(err, ErrConflict) {
			t.Fatalf("second promote: %v", err)
		}
		// re-enrollment (UpsertAgent) clears a pending renewal
		if err := s.SetPendingCert(ctx, "a1", "p2", "p3", exp); err != nil {
			t.Fatal(err)
		}
		got.CertSerial, got.PendingSerial, got.PendingNotAfter = "enrolled", "", time.Time{}
		if err := s.UpsertAgent(ctx, got); err != nil {
			t.Fatal(err)
		}
		if g, _ := s.GetAgent(ctx, "a1"); g.PendingSerial != "" || g.CertSerial != "enrolled" {
			t.Fatalf("%+v", g)
		}
	})
}

func testSchedule(id, name string, next time.Time) api.Schedule {
	return api.Schedule{
		ID: id, Name: name, Kind: api.ScheduleCron, Cron: "0 3 * * *", TZ: "Asia/Seoul", JobType: "noop",
		Params: json.RawMessage(`{"sleep":"1s"}`), Target: api.Target{Env: api.EnvDev, Hosts: []string{"db-a", "db-b"}},
		MaxParallel: 1, Window: 4 * time.Hour, HaltOnFailure: true, Misfire: api.MisfireSkip, Enabled: true,
		CreatedBy: "tester", CreatedAt: t0, NextRunAt: &next,
	}
}

func TestContractSchedules(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		next := t0.Add(time.Hour)
		if err := s.CreateSchedule(ctx, testSchedule("s1", "nightly", next)); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSchedule(ctx, testSchedule("s2", "nightly", next)); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate name: %v", err)
		}
		other := testSchedule("s3", "later", t0.Add(2*time.Hour))
		other.Enabled = false
		if err := s.CreateSchedule(ctx, other); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"s1", "nightly"} {
			got, err := s.GetSchedule(ctx, key)
			if err != nil || got.ID != "s1" || got.Window != 4*time.Hour || len(got.Target.Hosts) != 2 ||
				!got.NextRunAt.Equal(next.Truncate(time.Microsecond)) || !got.HaltOnFailure {
				t.Fatalf("get %s: %+v %v", key, got, err)
			}
		}
		if _, err := s.GetSchedule(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("get unknown: %v", err)
		}
		if l, _ := s.ListSchedules(ctx); len(l) != 2 || l[0].Name != "later" {
			t.Fatalf("list: %+v", l)
		}
		if d, _ := s.DueSchedules(ctx, t0); len(d) != 0 {
			t.Fatalf("nothing due yet: %+v", d)
		}
		// disabled schedules are never due
		if d, _ := s.DueSchedules(ctx, t0.Add(3*time.Hour)); len(d) != 1 || d[0].ID != "s1" {
			t.Fatalf("due: %+v", d)
		}
		if err := s.SetScheduleEnabled(ctx, "s3", true, &next); err != nil {
			t.Fatal(err)
		}
		if d, _ := s.DueSchedules(ctx, next); len(d) != 2 {
			t.Fatalf("enabled schedule not due: %+v", d)
		}
		if err := s.SetScheduleEnabled(ctx, "ghost", true, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("enable unknown: %v", err)
		}
	})
}

func fireTwoJobs(t *testing.T, s Store, maxParallel int, halt bool) {
	t.Helper()
	mustAgent(t, s, "a1", "db-a")
	mustAgent(t, s, "a2", "db-b")
	mustAgent(t, s, "a3", "db-c")
	next := t0.Add(time.Hour)
	if err := s.CreateSchedule(ctx, testSchedule("s1", "nightly", next)); err != nil {
		t.Fatal(err)
	}
	var jobs []api.Job
	for i, a := range []string{"a1", "a2", "a3"} {
		nb := next
		jobs = append(jobs, api.Job{ID: "sj" + strconv.Itoa(i), Type: "noop", AgentID: a, Hostname: "h", Env: api.EnvDev,
			State: api.JobPending, CreatedBy: "tester", CreatedAt: next.Add(time.Duration(i) * time.Microsecond),
			NotBefore: &nb, ScheduleID: "s1", RunID: "r1"})
	}
	later := next.Add(24 * time.Hour)
	f := Fire{ScheduleID: "s1", ExpectedNext: next, NewNext: &later, Jobs: jobs, Run: api.ScheduleRun{
		ID: "r1", ScheduleID: "s1", RunAt: next, FiredAt: next, Status: api.RunStarted, MaxParallel: maxParallel, HaltOnFailure: halt}}
	if err := s.FireSchedule(ctx, f); err != nil {
		t.Fatal(err)
	}
	f.Run.ID = "r1b"
	if err := s.FireSchedule(ctx, f); !errors.Is(err, ErrConflict) {
		t.Fatalf("second fire of the same slot: %v", err)
	}
}

func TestContractFireAndParallel(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		fireTwoJobs(t, s, 2, true)
		sc, _ := s.GetSchedule(ctx, "s1")
		if sc.NextRunAt == nil || !sc.NextRunAt.Equal(t0.Add(25*time.Hour).Truncate(time.Microsecond)) || sc.LastRunAt == nil {
			t.Fatalf("schedule not advanced: %+v", sc)
		}
		runs, _ := s.ListScheduleRuns(ctx, "s1", 10)
		if len(runs) != 1 || runs[0].Jobs != 3 || runs[0].MaxParallel != 2 {
			t.Fatalf("runs: %+v", runs)
		}
		if l, _ := s.ListJobs(ctx, JobFilter{RunID: "r1"}); len(l) != 3 || l[0].ScheduleID != "s1" {
			t.Fatalf("jobs of run: %+v", l)
		}
		at := t0.Add(2 * time.Hour)
		claim := func(agent string) *api.Job {
			j, err := s.ClaimNextJob(ctx, agent, at)
			if err != nil {
				t.Fatal(err)
			}
			return j
		}
		if claim("a1") == nil || claim("a2") == nil {
			t.Fatal("first two jobs of the run must be claimable")
		}
		if j := claim("a3"); j != nil {
			t.Fatalf("max_parallel 2 exceeded: %s claimed", j.ID)
		}
		if _, err := s.UpdateJob(ctx, "sj0", JobUpdate{From: api.JobAccepted, To: api.JobFailed, Time: at}); err != nil {
			t.Fatal(err)
		}
		if j := claim("a3"); j == nil {
			t.Fatal("a finished job must free a slot")
		}
	})
}

func TestContractHaltRun(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		fireTwoJobs(t, s, 1, true)
		if j, _ := s.ClaimNextJob(ctx, "a1", t0.Add(2*time.Hour)); j == nil {
			t.Fatal("claim")
		}
		n, err := s.HaltRun(ctx, "r1", "sj0 failed", t0.Add(3*time.Hour))
		if err != nil || n != 2 {
			t.Fatalf("halt canceled %d: %v", n, err)
		}
		if n, _ := s.HaltRun(ctx, "r1", "again", t0); n != 0 {
			t.Fatalf("halted twice: %d", n)
		}
		runs, _ := s.ListScheduleRuns(ctx, "s1", 0)
		if runs[0].Status != api.RunHalted || runs[0].Message != "sj0 failed" {
			t.Fatalf("%+v", runs[0])
		}
		for id, want := range map[string]api.JobState{"sj0": api.JobAccepted, "sj1": api.JobCanceled, "sj2": api.JobCanceled} {
			if j, _ := s.GetJob(ctx, id); j.State != want {
				t.Fatalf("%s is %s, want %s", id, j.State, want)
			}
		}
		if _, err := s.HaltRun(ctx, "ghost", "", t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("halt unknown: %v", err)
		}
	})
	forEach(t, func(t *testing.T, s Store) {
		fireTwoJobs(t, s, 1, false) // halt_on_failure off
		if n, err := s.HaltRun(ctx, "r1", "x", t0); n != 0 || err != nil {
			t.Fatalf("run without halt_on_failure halted: %d %v", n, err)
		}
	})
}

func TestContractParallelLimitUnderConcurrency(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		next := t0.Add(time.Hour)
		if err := s.CreateSchedule(ctx, testSchedule("s1", "wide", next)); err != nil {
			t.Fatal(err)
		}
		var jobs []api.Job
		var agents []string
		for i := range 8 {
			id := "a" + strconv.Itoa(i)
			mustAgent(t, s, id, "db-"+id)
			agents = append(agents, id)
			jobs = append(jobs, api.Job{ID: "pj" + strconv.Itoa(i), Type: "noop", AgentID: id, Hostname: "h", Env: api.EnvDev,
				State: api.JobPending, CreatedBy: "tester", CreatedAt: next, ScheduleID: "s1", RunID: "r1"})
		}
		if err := s.FireSchedule(ctx, Fire{ScheduleID: "s1", ExpectedNext: next, Jobs: jobs, Run: api.ScheduleRun{
			ID: "r1", ScheduleID: "s1", RunAt: next, FiredAt: next, Status: api.RunStarted, MaxParallel: 3}}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		claimed := 0
		for _, a := range agents {
			wg.Add(1)
			go func() {
				defer wg.Done()
				j, err := s.ClaimNextJob(ctx, a, next)
				if err != nil {
					t.Error(err)
					return
				}
				if j != nil {
					mu.Lock()
					claimed++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if claimed != 3 {
			t.Fatalf("max_parallel 3, but %d jobs were claimed concurrently", claimed)
		}
	})
}

func TestContractSecrets(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db-a")
		mustAgent(t, s, "a2", "db-b")
		put := func(agent, name, val string) int {
			t.Helper()
			v, err := s.PutSecret(ctx, agent, name, "agent", t0, func(v int) (string, []byte, []byte, error) {
				return "k1", []byte("w" + strconv.Itoa(v)), []byte(val), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		if v := put("a1", "mysql.dba_agent", "one"); v != 1 {
			t.Fatalf("first version %d", v)
		}
		if v := put("a1", "mysql.dba_agent", "two"); v != 2 {
			t.Fatalf("second version %d", v)
		}
		put("a2", "mysql.dba_agent", "other")
		if _, err := s.PutSecret(ctx, "ghost", "x", "agent", t0, func(int) (string, []byte, []byte, error) {
			return "k1", nil, nil, nil
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("secret of unknown agent: %v", err)
		}
		r, err := s.GetSecret(ctx, "a1", "mysql.dba_agent", 0)
		if err != nil || r.Version != 2 || string(r.Ciphertext) != "two" || string(r.WrappedDEK) != "w2" {
			t.Fatalf("latest: %+v %v", r, err)
		}
		if r, _ := s.GetSecret(ctx, "a1", "mysql.dba_agent", 1); string(r.Ciphertext) != "one" {
			t.Fatalf("version 1: %+v", r)
		}
		if _, err := s.GetSecret(ctx, "a1", "nope", 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		if l, _ := s.ListSecrets(ctx, "a1"); len(l) != 2 || l[0].Ciphertext != nil {
			t.Fatalf("list must not carry sealed bytes: %+v", l)
		}
		if l, _ := s.ListSecrets(ctx, ""); len(l) != 3 {
			t.Fatalf("list all: %d", len(l))
		}
		// concurrent writers get distinct versions
		var wg sync.WaitGroup
		for range 5 {
			wg.Add(1)
			go func() { defer wg.Done(); put("a2", "keyfile", "k") }()
		}
		wg.Wait()
		if r, _ := s.GetSecret(ctx, "a2", "keyfile", 0); r.Version != 5 {
			t.Fatalf("concurrent puts: latest version %d", r.Version)
		}
		// rewrap is all or nothing
		boom := errors.New("boom")
		calls := 0
		if _, err := s.RewrapSecrets(ctx, func(r SecretRecord) (string, []byte, error) {
			if calls++; calls == 3 {
				return "", nil, boom
			}
			return "k2", []byte("x"), nil
		}); !errors.Is(err, boom) {
			t.Fatalf("rewrap error: %v", err)
		}
		if ids, _ := s.SecretKeyIDs(ctx); len(ids) != 1 || ids[0] != "k1" {
			t.Fatalf("failed rewrap changed keys: %v", ids)
		}
		n, err := s.RewrapSecrets(ctx, func(r SecretRecord) (string, []byte, error) {
			return "k2", append([]byte("re-"), r.WrappedDEK...), nil
		})
		if err != nil || n != 8 {
			t.Fatalf("rewrap %d %v", n, err)
		}
		if ids, _ := s.SecretKeyIDs(ctx); len(ids) != 1 || ids[0] != "k2" {
			t.Fatalf("key ids after rewrap: %v", ids)
		}
		if r, _ := s.GetSecret(ctx, "a1", "mysql.dba_agent", 2); string(r.WrappedDEK) != "re-w2" || string(r.Ciphertext) != "two" {
			t.Fatalf("after rewrap: %+v", r)
		}
	})
}

func TestContractOfflineAndExpiry(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db-a") // enrolled at t0, never seen
		cutoff := t0.Add(-time.Minute)
		if ok, err := s.MarkAgentOffline(ctx, "a1", cutoff, t0); ok || err != nil {
			t.Fatalf("enrolled after cutoff must not be offline: %v %v", ok, err)
		}
		at := t0.Add(10 * time.Minute)
		if ok, _ := s.MarkAgentOffline(ctx, "a1", t0.Add(5*time.Minute), at); !ok {
			t.Fatal("not marked offline")
		}
		if ok, _ := s.MarkAgentOffline(ctx, "a1", t0.Add(5*time.Minute), at); ok {
			t.Fatal("marked offline twice")
		}
		if a, _ := s.GetAgent(ctx, "a1"); a.OfflineSince == nil || !a.OfflineSince.Equal(at.Truncate(time.Microsecond)) {
			t.Fatalf("offline_since: %+v", a.OfflineSince)
		}
		was, err := s.TouchAgent(ctx, "a1", api.HeartbeatRequest{}, at.Add(time.Minute))
		if err != nil || was == nil {
			t.Fatalf("heartbeat must report the recovery: %v %v", was, err)
		}
		if was, _ := s.TouchAgent(ctx, "a1", api.HeartbeatRequest{}, at.Add(2*time.Minute)); was != nil {
			t.Fatal("recovery reported twice")
		}
		if _, err := s.MarkAgentOffline(ctx, "ghost", at, at); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown agent: %v", err)
		}

		mustAgent(t, s, "a2", "db-b")
		past, future := t0.Add(time.Minute), t0.Add(time.Hour)
		mustJob(t, s, "j1", "a1", t0, func(j *api.Job) { j.NotAfter = &past })
		mustJob(t, s, "j2", "a2", t0, func(j *api.Job) { j.NotAfter = &past })
		mustJob(t, s, "j3", "a1", t0, func(j *api.Job) { j.NotAfter = &future })
		mustJob(t, s, "j4", "a1", t0, nil)
		got, err := s.ExpireJobs(ctx, t0.Add(2*time.Minute))
		if err != nil || len(got) != 2 || got[0].ID != "j1" || got[1].State != api.JobExpired {
			t.Fatalf("expired %+v %v", got, err)
		}
		if again, _ := s.ExpireJobs(ctx, t0.Add(2*time.Minute)); len(again) != 0 {
			t.Fatalf("expired twice: %+v", again)
		}
		if j, _ := s.GetJob(ctx, "j3"); j.State != api.JobPending {
			t.Fatalf("j3 %s", j.State)
		}
	})
}

func TestContractCompat(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		rules, err := s.ListCompat(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) != 1 || rules[0].ServerPackage != "mysql" || rules[0].Series != api.CompatAny ||
			rules[0].ToolPackage != "mysql-shell" || rules[0].MinToolVersion != "" {
			t.Fatalf("seeded rules: %+v", rules)
		}
		r := api.CompatRule{ServerPackage: "mongodb", Series: "9.0", ToolRepo: "mongodb-tools100",
			ToolPackage: "mongodb-tools", MinToolVersion: "100.14.0", Note: "x", UpdatedBy: "alice", UpdatedAt: t0}
		if err := s.PutCompat(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.MinToolVersion = "100.15.0"
		if err := s.PutCompat(ctx, r); err != nil {
			t.Fatal(err)
		}
		rules, _ = s.ListCompat(ctx)
		if len(rules) != 2 || rules[0].ServerPackage != "mongodb" || rules[0].MinToolVersion != "100.15.0" ||
			!rules[0].UpdatedAt.Equal(t0) || rules[0].UpdatedBy != "alice" {
			t.Fatalf("after put: %+v", rules)
		}
		if err := s.DeleteCompat(ctx, "mongodb", "9.0"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteCompat(ctx, "mongodb", "9.0"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second delete: %v", err)
		}
	})
}

func TestContractInventory(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		a := mustAgent(t, s, "a-inv", "db-inv")
		inv := api.Inventory{OSRelease: "Amazon Linux 2023", MetricsPort: 9900,
			Packages:  []api.InstalledPackage{{Name: "dba-agent", EVR: "2:0.2.0-1.DBA", Arch: "x86_64"}},
			Exporters: []api.ExporterStatus{{Name: "node_exporter", Port: 9100, EVR: "2:1.13.1-1.DBA", Active: true, Enabled: true}}}
		if err := s.SetInventory(ctx, a.ID, inv, t0); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetAgent(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Inventory == nil || got.InventoryAt == nil || !got.InventoryAt.Equal(t0) ||
			got.Inventory.Exporters[0].Name != "node_exporter" || got.Inventory.Packages[0].EVR != "2:0.2.0-1.DBA" {
			t.Fatalf("inventory: %+v at %v", got.Inventory, got.InventoryAt)
		}
		// re-enrollment (upsert) keeps it; heartbeats too
		a.CertSerial = "s-new"
		if err := s.UpsertAgent(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TouchAgent(ctx, a.ID, api.HeartbeatRequest{AgentVersion: "0.2.0", Address: "10.0.1.5"}, t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TouchAgent(ctx, a.ID, api.HeartbeatRequest{AgentVersion: "0.2.0"}, t0.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		all, _ := s.ListAgents(ctx)
		if len(all) != 1 || all[0].Inventory == nil || all[0].Inventory.MetricsPort != 9900 || all[0].Address != "10.0.1.5" {
			t.Fatalf("after upsert and heartbeats: %+v", all)
		}
		if err := s.SetInventory(ctx, "nope", inv, t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown agent: %v", err)
		}
	})
}

func TestContractBackups(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mk := func(id, host string, env api.Env, started time.Time, status string) api.Backup {
			return api.Backup{ID: id, AgentID: "a-" + host, Status: status, RecordedAt: started.Add(time.Hour),
				Manifest: api.Manifest{BackupID: id, Env: env, Hostname: host, Engine: "mysql", StartedAt: started,
					FinishedAt: started.Add(time.Minute), Prefix: "backups/" + string(env) + "/" + host + "/mysql/full/" + id + "/",
					Position: api.BackupPosition{GTIDExecuted: "uuid:1-5", BinlogFile: "mysql-bin.000002", BinlogPos: 157}, StoredBytes: 42}}
		}
		for _, b := range []api.Backup{
			mk("b1", "db1", api.EnvProd, t0, api.BackupOK),
			mk("b2", "db1", api.EnvProd, t0.Add(24*time.Hour), api.BackupOK),
			mk("b3", "db1", api.EnvProd, t0.Add(48*time.Hour), api.BackupFailed),
			mk("b4", "db2", api.EnvDev, t0.Add(time.Hour), api.BackupOK),
		} {
			if err := s.PutBackup(ctx, b); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.GetBackup(ctx, "b2")
		if err != nil || got.Manifest.Position.BinlogPos != 157 || !got.Manifest.StartedAt.Equal(t0.Add(24*time.Hour)) || got.AgentID != "a-db1" {
			t.Fatalf("get: %+v %v", got, err)
		}
		if _, err := s.GetBackup(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		ids := func(f BackupFilter) string {
			bs, err := s.ListBackups(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, b := range bs {
				out = append(out, b.ID)
			}
			return strings.Join(out, ",")
		}
		if got := ids(BackupFilter{Hostname: "db1"}); got != "b3,b2,b1" {
			t.Fatalf("db1: %s", got)
		}
		if got := ids(BackupFilter{Hostname: "db1", Status: api.BackupOK, Limit: 1}); got != "b2" {
			t.Fatalf("latest ok: %s", got)
		}
		if got := ids(BackupFilter{Env: api.EnvDev}); got != "b4" {
			t.Fatalf("dev: %s", got)
		}
		// a retried report replaces the record
		b3 := mk("b3", "db1", api.EnvProd, t0.Add(48*time.Hour), api.BackupOK)
		if err := s.PutBackup(ctx, b3); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkBackupDeleted(ctx, "b1", t0.Add(10*24*time.Hour), "alice"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetBackupVerified(ctx, "b2", t0.Add(30*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkBackupDeleted(ctx, "nope", t0, "alice"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete missing: %v", err)
		}
		if got := ids(BackupFilter{Hostname: "db1", Status: api.BackupOK}); got != "b3,b2" {
			t.Fatalf("after delete: %s", got)
		}
		b1, _ := s.GetBackup(ctx, "b1")
		b2, _ := s.GetBackup(ctx, "b2")
		if b1.Status != api.BackupDeleted || b1.DeletedAt == nil || b2.VerifiedAt == nil || !b2.VerifiedAt.Equal(t0.Add(30*time.Hour)) {
			t.Fatalf("states: %+v %+v", b1, b2)
		}
	})
}

func TestContractBackupPolicies(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		env := api.DefaultBackupPolicy(api.EnvProd, "mysql")
		env.UpdatedBy, env.UpdatedAt = "alice", t0
		host := env
		host.Hostname, host.Cron, host.Enabled, host.Retention.Daily, host.LocalMaxGB = "db1", "30 2 * * *", false, 3, 500
		dev := api.DefaultBackupPolicy(api.EnvDev, "mysql")
		dev.UpdatedBy, dev.UpdatedAt = "bob", t0
		for _, p := range []api.BackupPolicy{host, env, dev} {
			if err := s.PutBackupPolicy(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.GetBackupPolicy(ctx, api.EnvProd, "db1", "mysql")
		if err != nil || got.Cron != "30 2 * * *" || got.Enabled || got.Retention != (api.Retention{Daily: 3, Weekly: 4, Monthly: 12}) ||
			got.BinlogDays != 7 || !got.UpdatedAt.Equal(t0) || got.TZ != "Asia/Seoul" || got.LocalMaxGB != 500 {
			t.Fatalf("get: %+v %v", got, err)
		}
		if _, err := s.GetBackupPolicy(ctx, api.EnvProd, "db2", "mysql"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		host.Threads = 8
		if err := s.PutBackupPolicy(ctx, host); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetBackupPolicy(ctx, api.EnvProd, "db1", "mysql"); got.Threads != 8 {
			t.Fatalf("replace: %+v", got)
		}
		list, err := s.ListBackupPolicies(ctx, api.EnvProd)
		if err != nil || len(list) != 2 || list[0].Hostname != "" || list[1].Hostname != "db1" {
			t.Fatalf("list prod: %+v %v", list, err)
		}
		if all, _ := s.ListBackupPolicies(ctx, ""); len(all) != 3 {
			t.Fatalf("list all: %d", len(all))
		}
		if err := s.DeleteBackupPolicy(ctx, api.EnvProd, "db1", "mysql"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteBackupPolicy(ctx, api.EnvProd, "db1", "mysql"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete twice: %v", err)
		}
	})
}

func TestContractStorages(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 15, 1, 2, 3, 0, time.UTC)
		st := api.Storage{Name: "archive", Bucket: "b2", Region: "ap-northeast-2", Prefix: "dba/", SSE: "aws:kms", KMSKey: "k1",
			Note: "long term", UpdatedBy: "alice", UpdatedAt: t0}
		if err := s.PutStorage(ctx, st); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetStorage(ctx, "archive")
		if err != nil || got != st {
			t.Fatalf("get %+v %v", got, err)
		}
		st.Region = "us-east-1"
		_ = s.PutStorage(ctx, st)
		_ = s.PutStorage(ctx, api.Storage{Name: "a2", Bucket: "b3", Region: "r", UpdatedBy: "bob", UpdatedAt: t0})
		list, err := s.ListStorages(ctx)
		if err != nil || len(list) != 2 || list[0].Name != "a2" || list[1].Region != "us-east-1" {
			t.Fatalf("list %+v %v", list, err)
		}
		if err := s.DeleteStorage(ctx, "a2"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteStorage(ctx, "a2"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second delete %v", err)
		}
		if _, err := s.GetStorage(ctx, "a2"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("deleted get %v", err)
		}

		rows := []api.StorageUsage{{Target: "s3:default", Hostname: "db1", Engine: "mysql", Env: api.EnvProd, Backups: 3, Bytes: 300},
			{Target: "local:/backup", Hostname: "db1", Engine: "mysql", Env: api.EnvProd, Backups: 2, Bytes: 200}}
		if err := s.PutStorageUsage(ctx, "2026-12-14", rows); err != nil {
			t.Fatal(err)
		}
		if err := s.PutStorageUsage(ctx, "2026-12-15", rows[:1]); err != nil {
			t.Fatal(err)
		}
		if err := s.PutStorageUsage(ctx, "2026-12-15", []api.StorageUsage{{Target: "s3:default", Hostname: "db1", Engine: "mysql", Env: api.EnvProd, Backups: 4, Bytes: 400}}); err != nil {
			t.Fatal(err)
		}
		u, err := s.ListStorageUsage(ctx, "2026-12-14")
		if err != nil || len(u) != 3 || u[0].Day != "2026-12-14" || u[0].Target != "local:/backup" || u[2].Bytes != 400 {
			t.Fatalf("usage %+v %v", u, err)
		}
		if u, _ := s.ListStorageUsage(ctx, "2026-12-15"); len(u) != 1 {
			t.Fatalf("since %+v", u)
		}
	})
}
