package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractAlerts(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		add := func(at time.Time, env api.Env, sev, text string) int64 {
			t.Helper()
			id, err := s.AddAlert(ctx, api.AlertRecord{At: at, Env: env, Severity: sev, Text: text, Status: "queued"})
			if err != nil || id == 0 {
				t.Fatalf("add %d %v", id, err)
			}
			return id
		}
		a := add(t0, api.EnvProd, "critical", "agent db-prod-01 is offline")
		b := add(t0.Add(time.Minute), api.EnvDev, "warning", "job j-1 (backup) on db-dev-01 failed")
		c := add(t0.Add(2*time.Minute), "", "info", "vault rekeyed "+strings.Repeat("가", 2000)) // 6000 bytes: cut at 4000
		if !(a < b && b < c) {
			t.Fatalf("ids %d %d %d", a, b, c)
		}
		if err := s.FinishAlert(ctx, a, "sent", "prod", 2, "", t0.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAlert(ctx, b, "failed", "default", 4, "slack answered 500", t0.Add(time.Minute+time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAlert(ctx, 9999, "sent", "", 1, "", t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown id: %v", err)
		}
		all, err := s.ListAlerts(ctx, AlertFilter{})
		if err != nil || len(all) != 3 || all[0].ID != c || all[2].ID != a {
			t.Fatalf("list %+v %v", all, err)
		}
		if got := all[2]; got.Status != "sent" || got.Channel != "prod" || got.Attempts != 2 || got.DoneAt == nil ||
			!got.DoneAt.Equal(t0.Add(time.Second)) || !got.At.Equal(t0) || got.Env != api.EnvProd || got.Severity != "critical" {
			t.Fatalf("round trip %+v", got)
		}
		if got := all[0]; len(got.Text) > 4000 || !strings.HasPrefix(got.Text, "vault rekeyed 가") || got.DoneAt != nil || got.Status != "queued" {
			t.Fatalf("long text %d %+v", len(got.Text), got.Status)
		}
		for _, tc := range []struct {
			f    AlertFilter
			want []int64
		}{
			{AlertFilter{Env: api.EnvDev}, []int64{b}},
			{AlertFilter{Global: true}, []int64{c}},
			{AlertFilter{Severity: "critical"}, []int64{a}},
			{AlertFilter{Status: "failed"}, []int64{b}},
			{AlertFilter{Text: "DB-PROD-01"}, []int64{a}}, // case does not matter
			{AlertFilter{Since: t0.Add(time.Minute)}, []int64{c, b}},
			{AlertFilter{Until: t0.Add(time.Minute)}, []int64{a}},
			{AlertFilter{BeforeID: c, Limit: 1}, []int64{b}},
		} {
			got, err := s.ListAlerts(ctx, tc.f)
			var ids []int64
			for _, x := range got {
				ids = append(ids, x.ID)
			}
			if err != nil || len(ids) != len(tc.want) || (len(ids) > 0 && (ids[0] != tc.want[0] || ids[len(ids)-1] != tc.want[len(tc.want)-1])) {
				t.Errorf("%+v: %v %v, want %v", tc.f, ids, err, tc.want)
			}
		}
		n, err := s.PurgeAlerts(ctx, t0.Add(90*time.Second))
		if err != nil || n != 2 {
			t.Fatalf("purge %d %v", n, err)
		}
		if left, _ := s.ListAlerts(ctx, AlertFilter{}); len(left) != 1 || left[0].ID != c {
			t.Fatalf("left %+v", left)
		}
		if err := s.FinishAlert(ctx, a, "sent", "prod", 1, "", t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("purged id: %v", err)
		}
		if d := add(t0.Add(3*time.Minute), api.EnvStg, "warning", "x"); d <= c {
			t.Fatalf("an id after a purge %d <= %d", d, c)
		}
	})
}

func TestContractAlertSummary(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		id, err := s.AddAlert(ctx, api.AlertRecord{At: t0, Env: api.EnvProd, Host: "db-prod-01", Severity: "critical",
			Text: "agent db-prod-01 is offline", Status: "queued"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetAlertThread(ctx, id, "C0123", "1766000000.000100"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetAlertThread(ctx, 9999, "C", "1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown id: %v", err)
		}
		a, err := s.GetAlert(ctx, id)
		if err != nil || a.Host != "db-prod-01" || a.SlackChannel != "C0123" || a.SlackTS != "1766000000.000100" || !a.At.Equal(t0) {
			t.Fatalf("get %+v %v", a, err)
		}
		if _, err := s.GetAlert(ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown alert: %v", err)
		}
		if l, _ := s.ListAlerts(ctx, AlertFilter{}); len(l) != 1 || l[0].Host != "db-prod-01" || l[0].SlackTS == "" {
			t.Fatalf("list %+v", l)
		}
		sid, err := s.AddAlertSummary(ctx, api.AlertSummary{AlertID: id, At: t0.Add(2 * time.Minute), Env: api.EnvProd,
			Host: "db-prod-01", Status: api.SummaryRunning, Model: "claude-opus-5-5"})
		if err != nil || sid == 0 {
			t.Fatalf("add summary %d %v", sid, err)
		}
		done := t0.Add(3 * time.Minute)
		prompt := strings.Repeat("로그 줄\n", 5000) // about 55KB
		if err := s.FinishAlertSummary(ctx, api.AlertSummary{ID: sid, Status: api.SummaryDone, Model: "claude-opus-5-5",
			Prompt: prompt, Response: "무슨 일: 디스크가 찼다", InputBytes: len(prompt), InputTokens: 12000, OutputTokens: 300,
			Posted: true, DoneAt: &done}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAlertSummary(ctx, api.AlertSummary{ID: 9999, Status: api.SummaryDone}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown summary: %v", err)
		}
		l, err := s.ListAlertSummaries(ctx, id)
		if err != nil || len(l) != 1 {
			t.Fatalf("summaries %+v %v", l, err)
		}
		if g := l[0]; g.Status != api.SummaryDone || g.Prompt != prompt || g.Response != "무슨 일: 디스크가 찼다" || !g.Posted ||
			g.InputTokens != 12000 || g.OutputTokens != 300 || g.DoneAt == nil || !g.DoneAt.Equal(done) || g.Host != "db-prod-01" ||
			g.Env != api.EnvProd || !g.At.Equal(t0.Add(2*time.Minute)) || g.InputBytes != len(prompt) {
			t.Fatalf("round trip %+v", g)
		}
		if l, _ := s.ListAlertSummaries(ctx, id+1); len(l) != 0 {
			t.Fatalf("other alert %+v", l)
		}
		if _, err := s.PurgeAlerts(ctx, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if l, _ := s.ListAlertSummaries(ctx, id); len(l) != 0 {
			t.Fatalf("purged %+v", l)
		}
	})
}

func TestContractAlertRules(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		id, err := s.AddAlert(ctx, api.AlertRecord{At: t0, Env: api.EnvProd, Kind: "agent.offline", Severity: "critical", Text: "x", Status: "muted"})
		if err != nil {
			t.Fatal(err)
		}
		if a, err := s.GetAlert(ctx, id); err != nil || a.Kind != "agent.offline" || a.Status != "muted" {
			t.Fatalf("kind round trip %+v %v", a, err)
		}
		if rs, err := s.ListAlertRules(ctx); err != nil || len(rs) != 0 {
			t.Fatalf("empty %v %v", rs, err)
		}
		six := 6 * 3600
		put := func(r api.AlertRule) {
			t.Helper()
			r.UpdatedBy, r.UpdatedAt = "alice", t0
			if err := s.PutAlertRule(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		put(api.AlertRule{Env: "prod", Kind: "replica.lag", Enabled: true, RepeatSec: &six})
		put(api.AlertRule{Env: "dev", Kind: "*", Enabled: true, MinSeverity: "warning"})
		put(api.AlertRule{Env: "global", Kind: "vault.export", Enabled: false})
		zero := 0
		put(api.AlertRule{Env: "prod", Kind: "replica.lag", Enabled: false, RepeatSec: &zero}) // replaces
		rs, err := s.ListAlertRules(ctx)
		if err != nil || len(rs) != 3 {
			t.Fatalf("list %+v %v", rs, err)
		}
		if rs[0].Env != "dev" || rs[0].Kind != "*" || rs[0].MinSeverity != "warning" || rs[0].RepeatSec != nil || !rs[0].Enabled {
			t.Fatalf("dev default %+v", rs[0])
		}
		if rs[1].Env != "global" || rs[1].Enabled {
			t.Fatalf("global %+v", rs[1])
		}
		if r := rs[2]; r.Env != "prod" || r.Enabled || r.RepeatSec == nil || *r.RepeatSec != 0 || r.UpdatedBy != "alice" || !r.UpdatedAt.Equal(t0) {
			t.Fatalf("prod %+v", r)
		}
		if err := s.DeleteAlertRule(ctx, "prod", "replica.lag"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteAlertRule(ctx, "prod", "replica.lag"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second delete %v", err)
		}
		if rs, _ := s.ListAlertRules(ctx); len(rs) != 2 {
			t.Fatalf("after delete %+v", rs)
		}
	})
}
