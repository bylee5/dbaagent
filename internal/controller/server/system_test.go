package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestSystemProblems: each failed check is one problem, the critical ones first.
func TestSystemProblems(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	ok := api.SystemStatus{
		Controller: api.SystemController{StartedAt: now.Add(-time.Hour), CAExpires: now.AddDate(5, 0, 0),
			AgentCertExpires: now.AddDate(1, 0, 0), DiskFree: 50, DiskTotal: 100},
		MetaDB: api.SystemMetaDB{OK: true}, ClickHouse: &api.SystemClickHouse{OK: true},
	}
	if ps := systemProblems(ok, now); len(ps) != 0 {
		t.Fatalf("healthy: %+v", ps)
	}
	sd := now.Add(-time.Hour)
	bad := ok
	bad.Controller.VaultSealed = true
	bad.Controller.CAExpires = now.AddDate(0, 0, 100)
	bad.Controller.AgentCertExpires = now.AddDate(0, 0, 10)
	bad.Controller.DiskFree = 5
	bad.MetaDB = api.SystemMetaDB{Error: "dial tcp: refused"}
	bad.ClickHouse = &api.SystemClickHouse{Error: "timeout", Disks: []api.SystemDisk{{Name: "default", Free: 1, Total: 100}}}
	bad.Slack.Failed24h = 3
	bad.Prometheus = api.SystemPrometheus{Configured: true, LastSDAt: &sd}
	ps := systemProblems(bad, now)
	var text []string
	for _, p := range ps {
		text = append(text, p.Severity+" "+p.Part+": "+p.Text)
	}
	all := strings.Join(text, "\n")
	for _, want := range []string{"critical meta_db: 메타DB에 접속할 수 없습니다: dial tcp: refused", "critical controller: vault가 봉인",
		"critical controller: 내부 CA 인증서가 100일 뒤", "warning controller: controller agent용 서버 인증서가 10일 뒤",
		"warning controller: 상태 폴더 디스크 여유가", "critical clickhouse: ClickHouse에 접속할 수 없습니다: timeout",
		"warning clickhouse: ClickHouse 디스크 default", "warning slack: 최근 24시간에 보내지 못한 Slack 알림이 3건",
		"warning prometheus: 모니터링 서버의 마지막 /sd 조회가 1시간 전입니다"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in\n%s", want, all)
		}
	}
	for i, p := range ps {
		if p.Severity == "critical" && i > 0 && ps[i-1].Severity != "critical" {
			t.Fatalf("critical after warning:\n%s", all)
		}
	}
	// never asked, but only after the controller has been up for a while
	bad = ok
	bad.Prometheus = api.SystemPrometheus{Configured: true}
	if ps := systemProblems(bad, now); len(ps) != 1 || !strings.Contains(ps[0].Text, "한 번도") {
		t.Fatalf("no /sd: %+v", ps)
	}
	bad.Controller.StartedAt = now.Add(-time.Minute)
	if ps := systemProblems(bad, now); len(ps) != 0 {
		t.Fatalf("just started: %+v", ps)
	}
}

// TestSystemPage: the page shows the checks; a failed one puts a chip in the top bar of every
// page, from the status a minute old at most.
func TestSystemPage(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	e.user("op", api.EnvDev, api.RoleViewer)
	c, _ := e.s.testSessionFor(t, "op", "full")
	get := func(path string, want, not []string) {
		t.Helper()
		w := call(e.h, "GET", path, c, nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d %.300s", path, w.Code, w.Body.String())
		}
		for _, x := range want {
			if !strings.Contains(w.Body.String(), x) {
				t.Errorf("%s: no %q", path, x)
			}
		}
		for _, x := range not {
			if strings.Contains(w.Body.String(), x) {
				t.Errorf("%s: has %q", path, x)
			}
		}
	}
	get("/system", []string{"<h1>시스템", `id="sys-ctl-h"`, "메타DB", ">memory<", "모든 확인을 통과했습니다",
		"로그 수집이 꺼져 있습니다", "설정 안 함", `href="/system" class="on"`}, []string{"시스템 이상"})
	// a Slack delivery failed: one warning, and the chip on the other pages
	id, err := e.st.AddAlert(e.ctx, api.AlertRecord{At: clock, Severity: "warning", Text: "x", Status: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.FinishAlert(e.ctx, id, "failed", "", 3, "slack 500", clock); err != nil {
		t.Fatal(err)
	}
	get("/system", []string{"최근 24시간에 보내지 못한 Slack 알림이 1건"}, nil)
	get("/servers", []string{`<a class="pill pill-bad" href="/system">시스템 이상 1</a>`}, nil)
}
