package store

import (
	"errors"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractLogExport(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAgent(t, s, "a1", "db1")
		mustJob(t, s, "j1", "a1", t0, nil)
		for i, st := range []api.JobState{api.JobRunning, api.JobSucceeded} {
			if err := s.AppendJobEvent(ctx, "j1", api.JobEvent{State: st, Message: "m", Time: t0.Add(time.Duration(i) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		_ = s.AppendAudit(ctx, AuditEntry{Time: t0, Actor: "alice", Action: "job.create", Target: "db1", Env: api.EnvDev, Params: []byte(`{"a":1}`)})
		_, _ = s.AddAlert(ctx, api.AlertRecord{At: t0, Env: api.EnvProd, Severity: "warning", Text: "x down", Status: "queued"})
		for _, k := range []string{"k1", "k2"} {
			if err := s.PutConfCopy(ctx, api.ConfCopy{Key: k, Env: api.EnvDev, Hostname: "db1", Engine: "mysql", Package: "mysql",
				Path: "/etc/my.cnf", Kind: "conf", Change: "edited", SHA256: "00", DetectedAt: t0, Location: "s3"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CreateDiagCapture(ctx, api.DiagCapture{ID: "20261208T030000Z-abcdef", Engine: "mysql", Trigger: "manual", Status: "ok",
			StartedAt: t0, FinishedAt: t0, AgentID: "a1", Hostname: "db1", Env: api.EnvDev, RecordedAt: t0}, nil); err != nil {
			t.Fatal(err)
		}

		jobs, err := s.ListLogExport(ctx, api.LogEventJob, "", 1)
		if err != nil || len(jobs) != 1 || jobs[0].State != string(api.JobRunning) || jobs[0].Host != "h" || jobs[0].Ref != "j1" {
			t.Fatalf("jobs %+v %v", jobs, err)
		}
		rest, _ := s.ListLogExport(ctx, api.LogEventJob, jobs[0].Pos, 10)
		if len(rest) != 1 || rest[0].State != string(api.JobSucceeded) {
			t.Fatalf("jobs after %s: %+v", jobs[0].Pos, rest)
		}
		au, _ := s.ListLogExport(ctx, api.LogEventAudit, "", 10)
		if len(au) != 1 || au[0].Actor != "alice" || au[0].Attrs["params"] != `{"a": 1}` && au[0].Attrs["params"] != `{"a":1}` {
			t.Fatalf("audit %+v", au)
		}
		al, _ := s.ListLogExport(ctx, api.LogEventAlert, "", 10)
		if len(al) != 1 || al[0].Env != api.EnvProd || al[0].Text != "x down" {
			t.Fatalf("alert %+v", al)
		}
		cf, _ := s.ListLogExport(ctx, api.LogEventConfChange, "", 1)
		if len(cf) != 1 || cf[0].Key != "k1" || !cf[0].TS.Equal(t0) {
			t.Fatalf("conf %+v", cf)
		}
		cf, _ = s.ListLogExport(ctx, api.LogEventConfChange, cf[0].Pos, 10)
		if len(cf) != 1 || cf[0].Key != "k2" {
			t.Fatalf("conf after: %+v", cf)
		}
		over := LogExportTimePos(t0.Add(-time.Minute), "")
		if cf, _ = s.ListLogExport(ctx, api.LogEventConfChange, over, 10); len(cf) != 2 {
			t.Fatalf("conf overlap: %+v", cf)
		}
		dg, _ := s.ListLogExport(ctx, api.LogEventDiag, "", 10)
		if len(dg) != 1 || dg[0].Ref != "20261208T030000Z-abcdef" || dg[0].Action != "manual" {
			t.Fatalf("diag %+v", dg)
		}

		if _, err := s.GetLogExportCursor(ctx, api.LogEventJob); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unset cursor: %v", err)
		}
		_ = s.PutLogExportCursor(ctx, api.LogEventJob, "2", t0)
		if p, _ := s.GetLogExportCursor(ctx, api.LogEventJob); p != "2" {
			t.Fatalf("cursor %q", p)
		}
		if ok, err := s.ClaimLogExport(ctx, "c1", t0, 2*time.Minute); !ok || err != nil {
			t.Fatalf("claim c1: %v %v", ok, err)
		}
		if ok, _ := s.ClaimLogExport(ctx, "c2", t0.Add(time.Minute), 2*time.Minute); ok {
			t.Fatal("c2 took a live lease")
		}
		if ok, _ := s.ClaimLogExport(ctx, "c1", t0.Add(time.Minute), 2*time.Minute); !ok {
			t.Fatal("c1 lost its lease")
		}
		if ok, _ := s.ClaimLogExport(ctx, "c2", t0.Add(4*time.Minute), 2*time.Minute); !ok {
			t.Fatal("c2 did not take an expired lease")
		}

		id, err := s.AddLogAuthException(ctx, api.LogAuthException{Env: api.EnvProd, Host: "db1", User: "mon", ExpiresAt: t0.Add(time.Hour),
			UpdatedBy: "alice", UpdatedAt: t0})
		if err != nil || id == 0 {
			t.Fatal(id, err)
		}
		list, _ := s.ListLogAuthExceptions(ctx)
		if len(list) != 1 || list[0].User != "mon" || !list[0].ExpiresAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("exceptions %+v", list)
		}
		if !list[0].Matches(api.EnvProd, "db1", "mon", "10.0.0.1", t0) || list[0].Matches(api.EnvProd, "db1", "mon", "", t0.Add(2*time.Hour)) {
			t.Fatal("matches")
		}
		if _, err := s.DeleteLogAuthException(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeleteLogAuthException(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete again: %v", err)
		}
	})
}
