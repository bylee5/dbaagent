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
