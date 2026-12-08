package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestNextRunUsesTimeZone(t *testing.T) {
	sc := api.Schedule{Kind: api.ScheduleCron, Cron: "0 3 * * *", TZ: "Asia/Seoul"}
	// 2026-12-08 10:00 KST = 01:00 UTC; next 03:00 KST is 2026-12-09 03:00 KST = 12-08 18:00 UTC
	n, err := nextRun(sc, time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC); !n.Equal(want) {
		t.Fatalf("next %s, want %s", n, want)
	}
	sc.Cron = "*/10 * * * * *" // seconds field
	n, _ = nextRun(sc, time.Date(2026, 12, 8, 1, 0, 3, 0, time.UTC))
	if n.Second() != 10 {
		t.Fatalf("seconds cron: %s", n)
	}
	if n, _ := nextRun(api.Schedule{Kind: api.ScheduleOnce}, time.Now()); n != nil {
		t.Fatal("once schedule has no next run")
	}
	for _, bad := range []api.Schedule{{Kind: api.ScheduleCron, Cron: "61 * * * *", TZ: "UTC"}, {Kind: api.ScheduleCron, Cron: "@daily", TZ: "Mars/Base"}} {
		if _, err := nextRun(bad, time.Now()); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestPlanRunMisfire(t *testing.T) {
	slot := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	sc := api.Schedule{Kind: api.ScheduleCron, Cron: "0 3 * * *", TZ: "Asia/Seoul", Window: time.Hour, NextRunAt: &slot}

	p, _ := planRun(sc, slot.Add(10*time.Minute)) // late but within the window
	if p.skip || !p.start.Equal(slot) || p.note != "" {
		t.Fatalf("on time: %+v", p)
	}
	p, _ = planRun(sc, slot.Add(3*24*time.Hour+time.Minute)) // controller was down for days
	if !p.skip || !strings.Contains(p.note, "missed") {
		t.Fatalf("skip: %+v", p)
	}
	if want := slot.Add(4 * 24 * time.Hour); !p.next.Equal(want) {
		t.Fatalf("missed slots must collapse: next %s, want %s", p.next, want)
	}
	sc.Misfire = api.MisfireRunOnce
	now := slot.Add(2 * time.Hour)
	p, _ = planRun(sc, now)
	if p.skip || !p.start.Equal(now) || !p.slot.Equal(slot) {
		t.Fatalf("run_once: %+v", p)
	}
}

func TestNewScheduleValidation(t *testing.T) {
	now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	at := now.Add(time.Hour)
	ok := api.CreateScheduleRequest{Name: "stg-update", JobType: "update", Target: api.Target{Env: api.EnvStg}, RunAt: &at}
	sc, err := newSchedule(ok, now)
	if err != nil {
		t.Fatal(err)
	}
	if sc.Kind != api.ScheduleOnce || sc.MaxParallel != 1 || sc.Window != defaultWindow || !sc.HaltOnFailure ||
		sc.Misfire != api.MisfireSkip || sc.TZ != defaultTZ || !sc.NextRunAt.Equal(at) {
		t.Fatalf("defaults: %+v", sc)
	}
	past := now.Add(-time.Hour)
	bad := map[string]func(r *api.CreateScheduleRequest){
		"name":        func(r *api.CreateScheduleRequest) { r.Name = "Bad Name" },
		"restore":     func(r *api.CreateScheduleRequest) { r.JobType = "restore" },
		"unknown":     func(r *api.CreateScheduleRequest) { r.JobType = "dance" },
		"env":         func(r *api.CreateScheduleRequest) { r.Target.Env = "qa" },
		"both":        func(r *api.CreateScheduleRequest) { r.Cron = "@daily" },
		"neither":     func(r *api.CreateScheduleRequest) { r.RunAt = nil },
		"past":        func(r *api.CreateScheduleRequest) { r.RunAt = &past },
		"parallel":    func(r *api.CreateScheduleRequest) { r.MaxParallel = 1000 },
		"window":      func(r *api.CreateScheduleRequest) { r.Window = time.Second },
		"misfire":     func(r *api.CreateScheduleRequest) { r.Misfire = "later" },
		"cron syntax": func(r *api.CreateScheduleRequest) { r.RunAt, r.Cron = nil, "every day" },
	}
	for name, mod := range bad {
		r := ok
		mod(&r)
		if _, err := newSchedule(r, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
