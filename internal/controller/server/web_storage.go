package server

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The storage page (docs/backup-redesign.md 11): what the backups take where, the named S3
// storages, each server's settings and usage, and what could be cleaned up.

// handleStorageUsage: GET /v1/storages/usage?days=30 (the daily snapshots retention writes).
func (s *Server) handleStorageUsage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	days := 30
	if n, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && n >= 1 && n <= 400 {
		days = n
	}
	rows, err := s.store.ListStorageUsage(r.Context(), s.now().In(kstZone).AddDate(0, 0, -days).Format("2006-01-02"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.StorageUsage{}
	for _, u := range rows {
		if o.can(u.Env, api.RoleViewer) {
			out = append(out, u)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type storageCard struct {
	Label, Value, Note, Class string
}

type storageRow struct {
	api.Storage
	Target  string // s3:<name> or local
	Where   string
	Backups int
	Bytes   int64
	Trend   string // SVG polyline points
	TrendTo string
	CanEdit bool
}

type serverUsage struct {
	Host, Engine string
	Env          api.Env
	Setting      string
	S3, Local    int64
	Backups      int
	LocalOnly    int
	Last         time.Time
}

type cleanupRow struct {
	Kind, What, Detail, Href, Class string
	Bytes                           int64
}

type storageView struct {
	Cards    []storageCard
	Storages []storageRow
	Servers  []serverUsage
	Cleanup  []cleanupRow
	Hosts    []restoreTarget // for the access check
	Admin    bool
	Edit     *api.Storage
	New      bool
	Errors   []string
}

func (s *Server) handleStoragePage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	v := storageView{Admin: s.adminEverywhere(o)}
	var sts []api.Storage
	if err := s.apiGet(r, "/v1/storages", &sts); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	var backups []api.Backup
	if err := s.apiGet(r, "/v1/backups?limit=5000", &backups); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	var usage []api.StorageUsage
	_ = s.apiGet(r, "/v1/storages/usage?days=30", &usage)
	var agents []api.Agent
	_ = s.apiGet(r, "/v1/agents", &agents)
	var pols []api.BackupPolicy
	_ = s.apiGet(r, "/v1/backup-policies", &pols)
	now := s.now()

	// live copies per target
	type agg struct {
		n     int
		bytes int64
	}
	byTarget := map[string]*agg{}
	add := func(t string, b int64) {
		a := byTarget[t]
		if a == nil {
			a = &agg{}
			byTarget[t] = a
		}
		a.n++
		a.bytes += b
	}
	var total, s3, local int64
	ok, localOnly, failed := 0, 0, 0
	servers := map[[2]string]*serverUsage{}
	for _, b := range backups {
		m := b.Manifest
		if b.Status == api.BackupFailed {
			failed++
			v.Cleanup = append(v.Cleanup, cleanupRow{Kind: "실패한 DB백업", What: m.Hostname + " " + b.ID, Detail: short(b.Message, 80),
				Href: "/backups?status=failed&host=" + m.Hostname, Class: "t-bad"})
			continue
		}
		if b.Status != api.BackupOK {
			continue
		}
		ok++
		k := [2]string{m.Hostname, m.Engine}
		su := servers[k]
		if su == nil {
			su = &serverUsage{Host: m.Hostname, Engine: m.Engine, Env: m.Env}
			servers[k] = su
		}
		su.Backups++
		if m.StartedAt.After(su.Last) {
			su.Last = m.StartedAt
		}
		live := m.LiveCopies()
		if m.LocationOf() == api.LocationLocal {
			localOnly++
			su.LocalOnly++
		}
		for _, c := range live {
			total += m.StoredBytes
			if c.Location == api.LocationLocal {
				local += m.StoredBytes
				su.Local += m.StoredBytes
				add("local", m.StoredBytes)
			} else {
				s3 += m.StoredBytes
				su.S3 += m.StoredBytes
				name := c.Storage
				if name == "" {
					name = api.DefaultStorage
				}
				add("s3:"+name, m.StoredBytes)
			}
		}
		if m.KindOf() == api.BackupManual && now.Sub(m.StartedAt) > 90*24*time.Hour {
			v.Cleanup = append(v.Cleanup, cleanupRow{Kind: "90일 넘은 수동 DB백업", What: m.Hostname + " " + b.ID,
				Detail: b.CreatedBy + ": " + short(m.Note, 60), Bytes: m.StoredBytes, Href: "/backups?kind=manual&host=" + m.Hostname})
		}
	}
	var oldBytes int64
	oldN := 0
	for _, a := range agents {
		if a.Inventory == nil || !o.can(a.Env, api.RoleViewer) {
			continue
		}
		for _, d := range a.Inventory.OldDirs {
			oldN++
			oldBytes += d.Bytes
			v.Cleanup = append(v.Cleanup, cleanupRow{Kind: "과거 데이터 디렉터리", What: a.Hostname + " " + d.Path,
				Detail: "DB복구가 " + d.MovedAt.In(kstZone).Format("2006-01-02 15:04") + "에 옮겨 둠", Bytes: d.Bytes, Href: "/restore#old-h"})
		}
		eng := ""
		for _, in := range a.Inventory.Instances {
			eng += in.Engine + " "
		}
		if eng != "" {
			v.Hosts = append(v.Hosts, restoreTarget{Host: a.Hostname, Env: a.Env, Engines: eng, Offline: a.OfflineSince != nil})
		}
	}
	sort.Slice(v.Hosts, func(i, j int) bool { return v.Hosts[i].Host < v.Hosts[j].Host })
	v.Cards = []storageCard{
		{Label: "DB백업이 쓰는 공간", Value: humanBytes(total), Note: fmt.Sprintf("S3 %s · 로컬 %s", humanBytes(s3), humanBytes(local))},
		{Label: "남아 있는 DB백업", Value: strconv.Itoa(ok), Note: fmt.Sprintf("실패 %d", failed)},
		{Label: "로컬에만 있는 DB백업", Value: strconv.Itoa(localOnly), Note: "서버를 잃으면 함께 잃습니다", Class: map[bool]string{true: "t-warn"}[localOnly > 0]},
		{Label: "과거 데이터 디렉터리", Value: humanBytes(oldBytes), Note: fmt.Sprintf("%d개 · DB복구 화면에서 정리", oldN)},
	}

	// storages: default, named, then local
	trend := func(target string) (string, string) {
		days := map[string]int64{}
		for _, u := range usage {
			t := u.Target
			if strings.HasPrefix(t, "local:") {
				t = "local"
			}
			if t == target {
				days[u.Day] += u.Bytes
			}
		}
		if len(days) == 0 {
			return "", ""
		}
		var max int64 = 1
		for _, b := range days {
			if b > max {
				max = b
			}
		}
		var pts []string
		start := now.In(kstZone).AddDate(0, 0, -29)
		last := ""
		for i := 0; i < 30; i++ {
			d := start.AddDate(0, 0, i).Format("2006-01-02")
			b, ok := days[d]
			if !ok {
				continue
			}
			pts = append(pts, fmt.Sprintf("%d,%.1f", i*10, 30-float64(b)/float64(max)*28))
			last = humanBytes(b)
		}
		return strings.Join(pts, " "), last
	}
	for _, st := range sts {
		row := storageRow{Storage: st, Target: "s3:" + st.Name, CanEdit: v.Admin && !st.Builtin,
			Where: "s3://" + st.Bucket + "/" + st.Prefix}
		if a := byTarget[row.Target]; a != nil {
			row.Backups, row.Bytes = a.n, a.bytes
		}
		row.Trend, row.TrendTo = trend(row.Target)
		v.Storages = append(v.Storages, row)
	}
	lr := storageRow{Storage: api.Storage{Name: "로컬"}, Target: "local", Where: "각 서버의 로컬 경로 (설정별)"}
	if a := byTarget["local"]; a != nil {
		lr.Backups, lr.Bytes = a.n, a.bytes
	}
	lr.Trend, lr.TrendTo = trend("local")
	v.Storages = append(v.Storages, lr)

	// servers: their settings and usage
	for _, p := range pols {
		if p.Hostname == "" { // an old env-wide row
			continue
		}
		k := [2]string{p.Hostname, p.Engine}
		su := servers[k]
		if su == nil {
			su = &serverUsage{Host: p.Hostname, Engine: p.Engine, Env: p.Env}
			servers[k] = su
		}
		switch {
		case !p.Enabled:
			su.Setting = "자동 DB백업 끔"
		case p.Location == api.LocationLocal:
			su.Setting = localSetting(p)
		case p.Location == api.LocationBoth:
			su.Setting = fmt.Sprintf("%s + S3 %s", localSetting(p), orDefault(p.Storage, api.DefaultStorage))
		default:
			su.Setting = "S3 " + orDefault(p.Storage, api.DefaultStorage)
		}
	}
	for _, su := range servers {
		if su.Setting == "" {
			su.Setting = "설정 안 함 (끔)"
		}
		if o.can(su.Env, api.RoleViewer) {
			v.Servers = append(v.Servers, *su)
		}
	}
	sort.Slice(v.Servers, func(i, j int) bool {
		a, b := v.Servers[i], v.Servers[j]
		if envRank(a.Env) != envRank(b.Env) {
			return envRank(a.Env) < envRank(b.Env)
		}
		return a.Host+a.Engine < b.Host+b.Engine
	})
	sort.SliceStable(v.Cleanup, func(i, j int) bool { return v.Cleanup[i].Bytes > v.Cleanup[j].Bytes })

	if v.Admin {
		if q.Get("new") != "" {
			v.New, v.Edit = true, &api.Storage{Region: "ap-northeast-2"}
		}
		if name := q.Get("edit"); name != "" {
			for _, st := range sts {
				if st.Name == name && !st.Builtin {
					st := st
					v.Edit = &st
				}
			}
		}
	}
	s.render(w, http.StatusOK, "layout", "storage", s.appPage(r, "/storage", v))
}

// localSetting is a backup policy's local directory as the storage page shows it.
func localSetting(p api.BackupPolicy) string {
	if p.LocalMaxGB > 0 {
		return fmt.Sprintf("로컬 %s (%d개, 최대 %dGB)", p.LocalPath, p.LocalKeep, p.LocalMaxGB)
	}
	return fmt.Sprintf("로컬 %s (%d개)", p.LocalPath, p.LocalKeep)
}
