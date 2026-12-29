package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// The system status (GET /v1/system, docs/webui.md 6.15): the controller itself, its meta DB,
// ClickHouse, Slack and the monitoring server's /sd. Read only; every operator may see it.

const (
	systemCacheFor   = time.Minute // the top bar's problem count reads a status this old at most
	systemCheckLimit = 10 * time.Second
	sdStaleAfter     = 10 * time.Minute // Prometheus asks /sd every minute or so
)

type systemState struct {
	started   time.Time
	agentCert atomic.Int64 // NotAfter (unix) of the listener certificates, 0 when not up
	webCert   atomic.Int64
	lastSD    atomic.Int64 // unix nano of the last /sd request

	mu      sync.Mutex
	last    *api.SystemStatus
	running bool
}

// certNotAfter is the end of a listener certificate (0 when it cannot be read).
func certNotAfter(c tls.Certificate) int64 {
	if c.Leaf != nil {
		return c.Leaf.NotAfter.Unix()
	}
	if len(c.Certificate) == 0 {
		return 0
	}
	x, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return 0
	}
	return x.NotAfter.Unix()
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.systemStatus(r.Context()))
}

// systemStatus checks everything now and keeps the result for the top bar.
func (s *Server) systemStatus(ctx context.Context) api.SystemStatus {
	ctx, cancel := context.WithTimeout(ctx, systemCheckLimit)
	defer cancel()
	now := s.now()
	st := api.SystemStatus{At: now}

	c := &st.Controller
	c.Version, c.StartedAt, c.StateDir = buildinfo.Version, s.system.started, s.cfg.StateDir
	if s.ca != nil && s.ca.Cert != nil {
		c.CAExpires = s.ca.Cert.NotAfter
	}
	if t := s.system.agentCert.Load(); t > 0 {
		c.AgentCertExpires = time.Unix(t, 0).UTC()
	}
	if t := s.system.webCert.Load(); t > 0 {
		c.WebCertExpires = time.Unix(t, 0).UTC()
	}
	if s.vault != nil {
		c.VaultSealedMode, c.VaultSealed = s.vault.SealedMode(), s.vault.Sealed()
	}
	if s.cfg.StateDir != "" {
		c.DiskFree, c.DiskTotal = diskSpace(s.cfg.StateDir)
	}

	if v, err := s.store.Health(ctx); err != nil {
		st.MetaDB.Error = err.Error()
	} else {
		st.MetaDB.OK, st.MetaDB.Schema = true, v
	}

	if s.logOn() {
		st.ClickHouse = s.systemClickHouse(ctx, now)
	}

	st.Slack.Configured = len(s.cfg.Slack.BotChannels) > 0 || s.cfg.Slack.WebhooksFile != ""
	if as, err := s.store.ListAlerts(ctx, store.AlertFilter{Limit: 1}); err == nil && len(as) > 0 {
		at := as[0].At
		st.Slack.LastAt, st.Slack.LastStatus = &at, as[0].Status
	}
	for _, status := range []string{"failed", "dropped"} {
		if as, err := s.store.ListAlerts(ctx, store.AlertFilter{Status: status, Since: now.Add(-24 * time.Hour), Limit: 500}); err == nil {
			st.Slack.Failed24h += len(as)
		}
	}

	st.Prometheus.Configured = s.cfg.Prometheus.Listen != "" && s.promToken != ""
	if t := s.system.lastSD.Load(); t > 0 {
		at := time.Unix(0, t).UTC()
		st.Prometheus.LastSDAt = &at
	}

	st.Problems = systemProblems(st, now)
	s.system.mu.Lock()
	s.system.last = &st
	s.system.mu.Unlock()
	return st
}

// systemProblems are the failed checks of st, the critical ones first.
func systemProblems(st api.SystemStatus, now time.Time) []api.SystemProblem {
	var ps []api.SystemProblem
	add := func(part, sev, format string, args ...any) {
		ps = append(ps, api.SystemProblem{Part: part, Severity: sev, Text: fmt.Sprintf(format, args...)})
	}
	days := func(t time.Time) int { return int(t.Sub(now).Hours() / 24) }
	c := st.Controller
	if !st.MetaDB.OK {
		add("meta_db", "critical", "메타DB에 접속할 수 없습니다: %s", st.MetaDB.Error)
	}
	if c.VaultSealed {
		add("controller", "critical", "vault가 봉인되어 있습니다. 비밀번호가 필요한 작업이 거부됩니다(dbactl vault unseal)")
	}
	if !c.CAExpires.IsZero() && days(c.CAExpires) < 180 {
		add("controller", "critical", "내부 CA 인증서가 %d일 뒤 만료됩니다. 만료되면 agent가 인증서를 갱신할 수 없습니다", days(c.CAExpires))
	}
	for _, x := range []struct {
		name string
		t    time.Time
	}{{"agent용", c.AgentCertExpires}, {"웹", c.WebCertExpires}} {
		if !x.t.IsZero() && days(x.t) < 30 {
			add("controller", "warning", "controller %s 서버 인증서가 %d일 뒤 만료됩니다(controller를 다시 시작하면 새로 만듭니다)", x.name, days(x.t))
		}
	}
	if c.DiskTotal > 0 && c.DiskFree*10 < c.DiskTotal {
		add("controller", "warning", "상태 폴더 디스크 여유가 %s뿐입니다(%d%%)", humanBytes(int64(c.DiskFree)), c.DiskFree*100/c.DiskTotal)
	}
	if ch := st.ClickHouse; ch != nil {
		if !ch.OK {
			add("clickhouse", "critical", "ClickHouse에 접속할 수 없습니다: %s", ch.Error)
		}
		for _, d := range ch.Disks {
			if d.Total > 0 && d.Free*10 < d.Total {
				add("clickhouse", "warning", "ClickHouse 디스크 %s 여유가 %s뿐입니다(%d%%)", d.Name, humanBytes(int64(d.Free)), d.Free*100/d.Total)
			}
		}
	}
	if st.Slack.Failed24h > 0 {
		add("slack", "warning", "최근 24시간에 보내지 못한 Slack 알림이 %d건 있습니다", st.Slack.Failed24h)
	}
	if st.Prometheus.Configured && now.Sub(c.StartedAt) > sdStaleAfter {
		switch at := st.Prometheus.LastSDAt; {
		case at == nil:
			add("prometheus", "warning", "controller가 시작한 뒤 모니터링 서버가 /sd를 한 번도 조회하지 않았습니다")
		case now.Sub(*at) > sdStaleAfter:
			add("prometheus", "warning", "모니터링 서버의 마지막 /sd 조회가 %s입니다(1분마다 조회해야 합니다)", humanSince(now.Sub(*at)))
		}
	}
	sort.SliceStable(ps, func(i, k int) bool { return ps[i].Severity == "critical" && ps[k].Severity != "critical" })
	return ps
}

// systemClickHouse reads the version, the disks and the size of each env's log database.
func (s *Server) systemClickHouse(ctx context.Context, now time.Time) *api.SystemClickHouse {
	ch := &api.SystemClickHouse{URL: s.cfg.Log.ClickHouseURL}
	c, err := s.readerClient(ctx)
	if err != nil {
		ch.Error = err.Error()
		return ch
	}
	query := func(sql string, each func([]byte) error) error {
		body, err := c.Query(ctx, sql+" SETTINGS output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow", nil)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(body), "\n") {
			if strings.TrimSpace(line) != "" {
				if err := each([]byte(line)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := query(`SELECT version() AS v`, func(b []byte) error {
		var row struct{ V string }
		err := json.Unmarshal(b, &row)
		ch.Version = row.V
		return err
	}); err != nil {
		ch.Error = err.Error()
		return ch
	}
	ch.OK = true
	if err := query(`SELECT name, free_space, total_space FROM system.disks ORDER BY name`, func(b []byte) error {
		var row struct {
			Name                    string
			Free_space, Total_space uint64
		}
		if err := json.Unmarshal(b, &row); err != nil {
			return err
		}
		ch.Disks = append(ch.Disks, api.SystemDisk{Name: row.Name, Free: row.Free_space, Total: row.Total_space})
		return nil
	}); err != nil {
		ch.Error = "system.disks: " + err.Error()
		if strings.Contains(err.Error(), "ACCESS_DENIED") {
			ch.Error = "system.disks: reader 계정에 SELECT ON system.disks 권한이 없습니다(deploy/clickhouse/apply.sh accounts로 권한을 다시 줍니다)"
		}
	}
	tables, err := s.logStorageAll(ctx)
	if err != nil {
		ch.Error = "log tables: " + err.Error()
		return ch
	}
	today := now.In(kstZone).Format("2006-01-02")
	byEnv := map[string]*api.SystemLogEnvSize{}
	biggest := map[string]uint64{}
	for _, t := range tables {
		env := string(t.Env)
		if env == "" {
			env = "global"
		}
		e := byEnv[env]
		if e == nil {
			e = &api.SystemLogEnvSize{Env: env}
			byEnv[env] = e
		}
		e.Rows += t.Rows
		e.Bytes += t.Bytes
		for _, d := range t.Daily {
			if d.Day == today {
				e.TodayRows += d.Rows
			}
		}
		if t.Oldest != nil {
			if day := t.Oldest.In(kstZone).Format("2006-01-02"); e.Oldest == "" || day < e.Oldest {
				e.Oldest = day
			}
		}
		if t.TTL != "" && t.Bytes >= biggest[env] {
			biggest[env], e.TTL = t.Bytes, t.TTL
		}
	}
	for _, env := range []string{"prod", "stg", "dev", "global"} {
		if e := byEnv[env]; e != nil {
			ch.Envs = append(ch.Envs, *e)
		}
	}
	return ch
}

// systemLast is the last status (nil before the first check), checked again in the background
// like systemProblemCount.
func (s *Server) systemLast() *api.SystemStatus {
	s.systemProblemCount()
	s.system.mu.Lock()
	defer s.system.mu.Unlock()
	return s.system.last
}

// systemProblemCount is the top bar's count: the last status, checked again in the background
// when it is older than a minute (a page never waits for ClickHouse).
func (s *Server) systemProblemCount() int {
	s.system.mu.Lock()
	last, stale := s.system.last, s.system.last == nil || s.now().Sub(s.system.last.At) > systemCacheFor
	start := stale && !s.system.running
	if start {
		s.system.running = true
	}
	s.system.mu.Unlock()
	if start {
		go func() {
			defer func() {
				s.system.mu.Lock()
				s.system.running = false
				s.system.mu.Unlock()
			}()
			s.systemStatus(context.Background())
		}()
	}
	if last == nil {
		return 0
	}
	return len(last.Problems)
}
