package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

// diagTriggerNameRe is the form of a trigger name (api.DiagTrigger).
var diagTriggerNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

// diagState is the controller's diag bookkeeping that is not in the store.
type diagState struct {
	viewed    sync.Map   // user|capture|day: prod detail already audited
	cacheMu   sync.Mutex // one extraction at a time
	totalMu   sync.Mutex
	warnedDay string      // the day the total limit was last reported to Slack
	limit     int64       // tests: the total limit in bytes instead of diag.max_total_gib
	rec       diagRecords // tests: UseMemoryDiag; else ClickHouse (diag_records.go)

	batchMu sync.Mutex
	window  time.Duration // 0: diagNotifyWindow
	pending map[string]*diagPending
}

type diagPending struct {
	env    api.Env
	lines  []string
	bodies []string // the lines with chips (notify.Sprintf)
}

// Limits of the controller's side (docs/diag.md 6.2, 7.3, 7.5).
const (
	diagCacheMax     = 2 << 30
	diagCacheIdle    = 24 * time.Hour
	diagNotifyWindow = 10 * time.Minute
	diagFailedKeep   = 7 * 24 * time.Hour
)

// SetDiagNotifyWindow sets how long a server's capture alerts are gathered (tests).
func (s *Server) SetDiagNotifyWindow(d time.Duration) {
	s.diag.batchMu.Lock()
	s.diag.window = d
	s.diag.batchMu.Unlock()
}

// ---------- the total limit ----------

// diagEnforceTotal deletes the oldest captures, every table's rows of them, while all bundles are
// over diag.max_total_gib (docs/diag.md 6.3).
func (s *Server) diagEnforceTotal(ctx context.Context) {
	s.diag.totalMu.Lock()
	defer s.diag.totalMu.Unlock()
	rec, err := s.diagStore()
	if err != nil {
		return
	}
	limit := int64(s.cfg.Diag.MaxTotalGiB) << 30
	if s.diag.limit > 0 {
		limit = s.diag.limit
	}
	if limit <= 0 {
		limit = 100 << 30
	}
	total, err := rec.total(ctx)
	if err != nil || total <= limit {
		return
	}
	deleted, freed := 0, int64(0)
	for total > limit {
		old, err := rec.list(ctx, store.DiagFilter{Status: api.DiagOK, Oldest: true, Limit: 100})
		if err != nil || len(old) == 0 {
			break
		}
		progress := false
		for _, d := range old {
			if total <= limit {
				break
			}
			if err := rec.remove(ctx, d); err != nil {
				s.log.Error("diag total limit: delete", "id", d.ID, "err", err)
				continue
			}
			progress = true
			s.diagDropCache(d.ID)
			total -= d.Size
			freed += d.Size
			deleted++
		}
		if !progress {
			break
		}
	}
	s.log.Warn("diag total limit: oldest captures deleted", "deleted", deleted, "bytes", freed, "limit_gib", s.cfg.Diag.MaxTotalGiB)
	day := s.now().Format("2006-01-02")
	if deleted > 0 && s.diag.warnedDay != day {
		s.diag.warnedDay = day
		text, body := notify.Sprintf("서버진단 수집이 전체 상한을 넘어 오래된 수집을 지웠습니다(오늘 처음 알림).\n상한: %dGiB\n지운 수집: %d건\n조치: 수집 정책이나 %s를 확인하세요",
			s.cfg.Diag.MaxTotalGiB, deleted, "diag.max_total_gib")
		s.sendAlert(notify.Event{Env: api.EnvProd, Severity: notify.Warning, Kind: kDiagCap.Key, Title: kDiagCap.Title, Text: text, Body: body})
	}
}

// diagExpire is when a capture's rows go: the policy's keep_days from its start, 7 days after
// it was recorded for a failed one (docs/diag.md 7.5).
func (s *Server) diagExpire(ctx context.Context, d api.DiagCapture) time.Time {
	if d.Status != api.DiagOK {
		return d.RecordedAt.Add(diagFailedKeep)
	}
	days := api.DefaultDiagPolicy(d.Env, d.Hostname, d.Engine).KeepDays
	if p, err := s.store.GetDiagPolicy(ctx, d.Env, d.Hostname, d.Engine); err == nil && p.KeepDays > 0 {
		days = p.KeepDays
	}
	return d.StartedAt.Add(time.Duration(days) * 24 * time.Hour)
}

// ---------- Slack ----------

// diagNotify tells Slack of a trigger capture when the policy says so: a server's captures are
// gathered for ten minutes into one message (docs/diag.md 7.6). Manual captures are not told.
func (s *Server) diagNotify(ctx context.Context, a api.Agent, d api.DiagCapture) {
	if d.Trigger == api.DiagManualTrigger {
		return
	}
	p, err := s.effectiveDiagPolicy(ctx, a.Env, a.Hostname, d.Engine)
	if err != nil || p.Notify != api.DiagNotifyInfo {
		return
	}
	line, body := notify.Sprintf("%s %s (%s)", d.Engine, d.Trigger, d.ID)
	if v, ok := d.Values[d.Trigger]; ok {
		line, body = notify.Sprintf("%s %s %s (%s)", d.Engine, d.Trigger, fmtNum(v), d.ID)
	}
	b := &s.diag
	b.batchMu.Lock()
	defer b.batchMu.Unlock()
	window := b.window
	if window <= 0 {
		window = diagNotifyWindow
	}
	if b.pending == nil {
		b.pending = map[string]*diagPending{}
	}
	pd := b.pending[a.Hostname]
	if pd == nil {
		pd = &diagPending{env: a.Env}
		b.pending[a.Hostname] = pd
		host := a.Hostname
		time.AfterFunc(window, func() { s.diagFlush(host) })
	}
	pd.lines = append(pd.lines, line)
	pd.bodies = append(pd.bodies, body)
}

func fmtNum(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.2f", v)
}

func (s *Server) diagFlush(host string) {
	b := &s.diag
	b.batchMu.Lock()
	pd := b.pending[host]
	delete(b.pending, host)
	b.batchMu.Unlock()
	if pd == nil || len(pd.lines) == 0 {
		return
	}
	sev := notify.Info
	if pd.env == api.EnvProd {
		sev = notify.Warning
	}
	text, body := notify.Sprintf("서버진단을 수집했습니다.\n서버: %s\n수집: %d건", host, len(pd.lines))
	s.sendAlert(notify.Event{Env: pd.env, Host: host, Severity: sev, Kind: kDiagCapture.Key, Title: kDiagCapture.Title,
		Text: text + "\n- " + strings.Join(pd.lines, "\n- "), Body: body + "\n- " + strings.Join(pd.bodies, "\n- ")})
}

// ---------- cache (docs/diag.md 7.3) ----------

func (s *Server) diagCacheRoot() string { return filepath.Join(s.cfg.StateDir, "diag-cache") }

const diagCacheMark = ".complete"

// diagCache unpacks the capture's bundle once and returns its directory.
func (s *Server) diagCache(ctx context.Context, d api.DiagCapture) (string, error) {
	if !api.DiagCaptureIDRe.MatchString(d.ID) {
		return "", fmt.Errorf("capture id %q", d.ID)
	}
	if d.Status != api.DiagOK {
		return "", store.ErrNotFound
	}
	dir := filepath.Join(s.diagCacheRoot(), d.ID)
	mark := filepath.Join(dir, diagCacheMark)
	now := s.now()
	if _, err := os.Stat(mark); err == nil {
		_ = os.Chtimes(mark, now, now)
		return dir, nil
	}
	s.diag.cacheMu.Lock()
	defer s.diag.cacheMu.Unlock()
	if _, err := os.Stat(mark); err == nil {
		return dir, nil
	}
	rec, err := s.diagStore()
	if err != nil {
		return "", err
	}
	data, err := rec.blob(ctx, d)
	if err != nil {
		return "", err
	}
	if sha256Hex(data) != d.SHA256 {
		return "", errors.New("the stored bundle does not match its sha256")
	}
	if err := os.MkdirAll(s.diagCacheRoot(), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(s.diagCacheRoot(), ".tmp-")
	if err != nil {
		return "", err
	}
	err = parse.ReadBundle(bytesReader(data), parse.DefaultLimits, func(name string, _ int64, r io.Reader) error {
		f, err := os.OpenFile(filepath.Join(tmp, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, r)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	})
	if err == nil {
		err = os.WriteFile(filepath.Join(tmp, diagCacheMark), nil, 0o600)
	}
	if err == nil {
		_ = os.RemoveAll(dir) // an earlier attempt that did not finish
		err = os.Rename(tmp, dir)
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	go s.diagTrimCache(d.ID)
	return dir, nil
}

func (s *Server) diagDropCache(id string) {
	if api.DiagCaptureIDRe.MatchString(id) {
		_ = os.RemoveAll(filepath.Join(s.diagCacheRoot(), id))
	}
}

// diagTrimCache removes unpacked captures unused for a day, then the least recently used ones
// while the cache is over its size; keep is the one just unpacked.
func (s *Server) diagTrimCache(keep string) {
	ents, err := os.ReadDir(s.diagCacheRoot())
	if err != nil {
		return
	}
	type entry struct {
		id   string
		used time.Time
		size int64
	}
	var list []entry
	var total int64
	now := s.now()
	for _, e := range ents {
		path := filepath.Join(s.diagCacheRoot(), e.Name())
		if strings.HasPrefix(e.Name(), ".tmp-") {
			if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > time.Hour {
				_ = os.RemoveAll(path)
			}
			continue
		}
		fi, err := os.Stat(filepath.Join(path, diagCacheMark))
		if err != nil {
			continue
		}
		if e.Name() != keep && now.Sub(fi.ModTime()) > diagCacheIdle {
			_ = os.RemoveAll(path)
			continue
		}
		var size int64
		files, _ := os.ReadDir(path)
		for _, f := range files {
			if i, err := f.Info(); err == nil {
				size += i.Size()
			}
		}
		list = append(list, entry{e.Name(), fi.ModTime(), size})
		total += size
	}
	sort.Slice(list, func(i, j int) bool { return list[i].used.Before(list[j].used) })
	for _, e := range list {
		if total <= diagCacheMax {
			break
		}
		if e.id == keep {
			continue
		}
		_ = os.RemoveAll(filepath.Join(s.diagCacheRoot(), e.id))
		total -= e.size
	}
}

// ---------- retention (docs/diag.md 7.5) ----------

// DiagRetentionStats is what one diag retention pass removed. Since D6 the rows go by
// ClickHouse TTL (expire_at); the pass only trims the controller's cache.
type DiagRetentionStats struct {
	Bundles int
	Records int
}

// DiagRetention trims the bundle cache (docs/diag.md 7.5).
func (s *Server) DiagRetention(ctx context.Context) (DiagRetentionStats, error) {
	s.diagTrimCache("")
	return DiagRetentionStats{}, ctx.Err()
}
