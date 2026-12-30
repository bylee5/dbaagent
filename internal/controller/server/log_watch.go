package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// Log source watch (docs/log-collection.md 5.3): every minute the controller reads the reported
// source states and alerts, in plain text (DESIGN 9.6):
//   - a source failing, or lagging over 15 minutes, for 15 minutes: warning, once; info when it
//     recovers;
//   - a rotated file not read to the end (gap): info;
//   - an EC2 or uploaded host whose env and engine are unknown (unmapped): info, once a day a host.
//
// A collector that stops reporting is the agent offline alert (monitor.go). States older than
// logStale are left alone: their agent is away and the offline alert covers it.

const (
	logWatchEvery = time.Minute
	logBadFor     = 15 * time.Minute
	logLagMax     = 15 * 60 // seconds
	logStale      = 5 * time.Minute
)

type logWatch struct {
	mu       sync.Mutex
	bad      map[string]time.Time // agent|source → since when it is failing or lagging
	alerted  map[string]bool      // agent|source → the warning went out
	gaps     map[string]int       // agent|source → gaps last seen
	unmapped map[string]string    // host → day (KST) of the last unmapped alert
}

func newLogWatch() *logWatch {
	return &logWatch{bad: map[string]time.Time{}, alerted: map[string]bool{}, gaps: map[string]int{}, unmapped: map[string]string{}}
}

func (s *Server) runLogWatch(ctx context.Context) {
	t := time.NewTicker(logWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.logWatchPass(ctx)
		}
	}
}

// logWatchPass checks the states once.
func (s *Server) logWatchPass(ctx context.Context) {
	sts, err := s.store.ListLogStatus(ctx, "")
	if err != nil {
		s.log.Warn("log watch: states not read", "err", err)
		return
	}
	now := s.now()
	if s.logWatch == nil {
		s.logWatch = newLogWatch()
	}
	w := s.logWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	seen := map[string]bool{}
	for _, st := range sts {
		if now.Sub(st.UpdatedAt) > logStale {
			continue
		}
		key := st.AgentID + "|" + st.Source
		seen[key] = true
		where := fmt.Sprintf("%s %s", st.Hostname, st.Source)

		bad := st.State == api.LogStateFailing || (st.State == api.LogStateOK && st.LagSec > logLagMax)
		if bad {
			since, ok := w.bad[key]
			if !ok {
				w.bad[key] = now
				since = now
			}
			if !w.alerted[key] && now.Sub(since) >= logBadFor {
				w.alerted[key] = true
				why := st.Error
				if st.State == api.LogStateOK {
					why = fmt.Sprintf("%.0f분 늦음", st.LagSec/60)
				}
				s.alertAbout(st.Env, where, notify.Warning, kLogSourceProblem, "로그 출처에 이상이 있습니다.\n출처: %s\n상태: %s (%s 동안, %s부터)\n내용: %s", where, st.State, roundMin(now.Sub(since)), kst(since), why)
			}
		} else if since, ok := w.bad[key]; ok {
			if w.alerted[key] {
				s.alertAbout(st.Env, where, notify.Info, kLogSourceRecovered, "로그 출처가 회복됐습니다.\n출처: %s\n이상 시작: %s", where, kst(since))
			}
			delete(w.bad, key)
			delete(w.alerted, key)
		}

		if prev, ok := w.gaps[key]; ok && st.Gaps > prev {
			s.alertAbout(st.Env, where, notify.Info, kLogTruncated, "교체된 로그 파일을 끝까지 읽지 못했습니다(빈 구간).\n출처: %s\n파일: %d개", where, st.Gaps-prev)
		}
		w.gaps[key] = st.Gaps

		if st.State == api.LogStateUnmapped {
			host := unmappedHost(st.Source)
			day := now.In(kstZone).Format("2006-01-02")
			if host != "" && w.unmapped[host] != day {
				w.unmapped[host] = day
				s.alertAbout(st.Env, host, notify.Info, kLogUnreadable, "env와 엔진을 몰라 로그를 읽지 않습니다.\n서버: %s\n조치: %s", host, "dbactl log ec2 map "+host+" --env <env> --engine <engine>")
			}
		}
	}
	for key := range w.gaps {
		if !seen[key] {
			delete(w.gaps, key)
			delete(w.bad, key)
			delete(w.alerted, key)
		}
	}
}

// unmappedHost is the host of an unmapped stream: ec2:<src>/<host>/<type>.
func unmappedHost(source string) string {
	_, rest, ok := strings.Cut(source, ":")
	if !ok {
		return ""
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[1]
}

func roundMin(d time.Duration) string { return d.Round(time.Minute).String() }
