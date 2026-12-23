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
	warnedDay string // the day the total limit was last reported to Slack
	limit     int64  // tests: the total limit in bytes instead of diag.max_total_gib

	batchMu sync.Mutex
	window  time.Duration // 0: diagNotifyWindow
	pending map[string]*diagPending
}

type diagPending struct {
	env   api.Env
	lines []string
}

// Limits of the controller's side (docs/diag.md 6.2, 7.3, 7.5).
const (
	diagCacheMax     = 2 << 30
	diagCacheIdle    = 24 * time.Hour
	diagNotifyWindow = 10 * time.Minute
	diagFailedKeep   = 7 * 24 * time.Hour
	diagDeletedKeep  = 30 * 24 * time.Hour
	diagMsgTotal     = "전체 상한"
	diagMsgRetention = "보존 기간 지남"
)

// SetDiagNotifyWindow sets how long a server's capture alerts are gathered (tests).
func (s *Server) SetDiagNotifyWindow(d time.Duration) {
	s.diag.batchMu.Lock()
	s.diag.window = d
	s.diag.batchMu.Unlock()
}

// ---------- the total limit ----------

// diagEnforceTotal deletes the oldest bundles while all of them are over diag.max_total_gib.
func (s *Server) diagEnforceTotal(ctx context.Context) {
	s.diag.totalMu.Lock()
	defer s.diag.totalMu.Unlock()
	limit := int64(s.cfg.Diag.MaxTotalGiB) << 30
	if s.diag.limit > 0 {
		limit = s.diag.limit
	}
	if limit <= 0 {
		limit = 20 << 30
	}
	total, err := s.store.DiagBlobBytes(ctx)
	if err != nil || total <= limit {
		return
	}
	deleted, freed := 0, int64(0)
	for total > limit {
		old, err := s.store.ListDiagCaptures(ctx, store.DiagFilter{Status: api.DiagOK, Oldest: true, Limit: 100})
		if err != nil || len(old) == 0 {
			break
		}
		for _, d := range old {
			if total <= limit {
				break
			}
			if err := s.store.DeleteDiagBlob(ctx, d.ID, diagMsgTotal, s.now()); err != nil {
				continue
			}
			s.diagDropCache(d.ID)
			total -= d.Size
			freed += d.Size
			deleted++
		}
	}
	s.log.Warn("diag total limit: oldest bundles deleted", "deleted", deleted, "bytes", freed, "limit_gib", s.cfg.Diag.MaxTotalGiB)
	day := s.now().Format("2006-01-02")
	if deleted > 0 && s.diag.warnedDay != day {
		s.diag.warnedDay = day
		s.sendAlert(notify.Event{Env: api.EnvProd, Severity: notify.Warning, Text: fmt.Sprintf(
			"진단 묶음이 전체 상한 %dGiB를 넘어 오래된 수집 %d건의 묶음을 지웠습니다(오늘 처음 알림). 수집 정책이나 diag.max_total_gib를 확인하세요.",
			s.cfg.Diag.MaxTotalGiB, deleted)})
	}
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
	line := fmt.Sprintf("%s %s", d.Engine, d.Trigger)
	if v, ok := d.Values[d.Trigger]; ok {
		line += " " + fmtNum(v)
	}
	line += " (" + d.ID + ")"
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
	text := fmt.Sprintf("%s 진단 수집 %d건: %s", host, len(pd.lines), strings.Join(pd.lines, ", "))
	s.sendAlert(notify.Event{Env: pd.env, Host: host, Severity: sev, Text: text})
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
	data, err := s.store.GetDiagBlob(ctx, d.ID)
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

// DiagRetentionStats is what one diag retention pass removed.
type DiagRetentionStats struct {
	Bundles int // bundles past keep_days
	Records int // failed and deleted records removed
}

// DiagRetention deletes bundles past their policy's keep_days, failed records after 7 days and
// deleted records 30 days after their bundle went.
func (s *Server) DiagRetention(ctx context.Context) (DiagRetentionStats, error) {
	var st DiagRetentionStats
	now := s.now()
	keep := map[[3]string]int{}
	keepDays := func(d api.DiagCapture) int {
		k := [3]string{string(d.Env), d.Hostname, d.Engine}
		if n, ok := keep[k]; ok {
			return n
		}
		n := api.DefaultDiagPolicy(d.Env, d.Hostname, d.Engine).KeepDays
		if p, err := s.store.GetDiagPolicy(ctx, d.Env, d.Hostname, d.Engine); err == nil {
			n = p.KeepDays
		}
		keep[k] = n
		return n
	}
	var since time.Time
	for {
		// the shortest keep is a day: nothing newer can go
		list, err := s.store.ListDiagCaptures(ctx, store.DiagFilter{Status: api.DiagOK, Oldest: true, Since: since, Until: now.Add(-24 * time.Hour), Limit: 500})
		if err != nil {
			return st, err
		}
		for _, d := range list {
			if now.Sub(d.StartedAt) < time.Duration(keepDays(d))*24*time.Hour {
				continue
			}
			if err := s.store.DeleteDiagBlob(ctx, d.ID, diagMsgRetention, now); err != nil && !errors.Is(err, store.ErrConflict) {
				return st, err
			}
			s.diagDropCache(d.ID)
			st.Bundles++
		}
		if len(list) < 500 {
			break
		}
		since = list[len(list)-1].StartedAt.Add(time.Microsecond)
	}
	for _, rule := range []struct {
		status string
		after  time.Duration
	}{{api.DiagFailed, diagFailedKeep}, {api.DiagDeleted, diagDeletedKeep}} {
		for {
			list, err := s.store.ListDiagCaptures(ctx, store.DiagFilter{Status: rule.status, Oldest: true, Until: now.Add(-rule.after), Limit: 500})
			if err != nil {
				return st, err
			}
			n := 0
			for _, d := range list {
				at := d.RecordedAt
				if d.DeletedAt != nil {
					at = *d.DeletedAt
				}
				if now.Sub(at) < rule.after {
					continue
				}
				if err := s.store.DeleteDiagCapture(ctx, d.ID); err != nil {
					return st, err
				}
				st.Records++
				n++
			}
			if len(list) < 500 || n == 0 {
				break
			}
		}
	}
	s.diagTrimCache("")
	return st, nil
}
