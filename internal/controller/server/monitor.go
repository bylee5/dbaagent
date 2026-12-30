package server

import (
	"context"
	"time"

	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// certWarnLeft: agents whose certificate expires sooner are reported once a day. A healthy
// agent renews at a third of the lifetime (30 days for 90-day certificates).
const certWarnLeft = 14 * 24 * time.Hour

var kstZone = func() *time.Location {
	if l, err := time.LoadLocation("Asia/Seoul"); err == nil {
		return l
	}
	return time.FixedZone("KST", 9*3600)
}()

// kst formats a time for people reading Slack.
func kst(t time.Time) string { return t.In(kstZone).Format("2006-01-02 15:04 KST") }

// runMonitor reports what only shows up over time: agents that stopped sending heartbeats,
// jobs that expired unclaimed (e.g. their agent is offline) and certificates that are not
// being renewed.
func (s *Server) runMonitor(ctx context.Context) {
	t := time.NewTicker(time.Duration(s.cfg.MonitorInterval))
	defer t.Stop()
	certWarned := map[string]string{} // agent ID -> day of the last warning
	for {
		s.monitorTick(ctx, certWarned)
		s.flushAlerts(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) monitorTick(ctx context.Context, certWarned map[string]string) {
	now := s.now()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("monitor: listing agents", "err", err)
		}
		return
	}
	cutoff := now.Add(-time.Duration(s.cfg.OfflineAfter))
	for _, a := range agents {
		marked, err := s.store.MarkAgentOffline(ctx, a.ID, cutoff, now)
		if err != nil {
			s.log.Error("monitor: marking agent offline", "agent", a.ID, "err", err)
			continue
		}
		if marked {
			last := "never"
			if !a.LastSeen.IsZero() {
				last = kst(a.LastSeen)
			}
			s.log.Warn("agent offline", "agent", a.ID, "host", a.Hostname, "last_seen", a.LastSeen)
			s.audit(ctx, "monitor", "agent.offline", a.ID, a.Env, map[string]string{"host": a.Hostname})
			s.alertHost(a.Env, a.Hostname, notify.Warning, kAgentOffline, "agent 연결이 끊겼습니다.\n서버: %s\n끊긴 시간: %s\n마지막 연결: %s",
				a.Hostname, time.Duration(s.cfg.OfflineAfter), last)
		}
		day := now.In(kstZone).Format("2006-01-02")
		if !a.CertNotAfter.IsZero() && a.CertNotAfter.Sub(now) < certWarnLeft && certWarned[a.ID] != day {
			certWarned[a.ID] = day
			s.alertAbout(a.Env, a.Hostname, notify.Warning, kAgentCert, "agent 인증서가 곧 만료되는데 아직 갱신되지 않았습니다.\n서버: %s\n만료: %s\n조치: 만료되면 새 bootstrap token이 필요합니다",
				a.Hostname, kst(a.CertNotAfter))
		}
	}

	expired, err := s.store.ExpireJobs(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("monitor: expiring jobs", "err", err)
		}
		return
	}
	for _, j := range expired {
		s.log.Warn("job expired", "job", j.ID, "host", j.Hostname, "type", j.Type)
		s.alertHostAbout(j.Env, j.Hostname, j.Hostname+" "+j.Type, notify.Warning, kJobExpired, "실행이 시작되지 못하고 만료됐습니다.\n서버: %s\n실행: %s (%s)\n시작 기한: %s", j.Hostname, j.ID, j.Type, kst(*j.NotAfter))
	}
	s.settleActiveChanges(ctx)
	s.settleActiveRollouts(ctx)
	s.autoUpgradeTick(ctx, now)
	s.credentialTick(ctx, now)
	s.mssqlPatchTick(ctx, now)
}
