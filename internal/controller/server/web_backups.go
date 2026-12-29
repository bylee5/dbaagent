package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The backup page (docs/webui.md 6.4): PITR spans per server over the last days, a point
// picker that leads to a restore test, and the backup list.

const pitrDays = 7

type pitrBar struct {
	Host, Engine string
	DB           string // a SQL Server database under its server's bar (docs/windows-mssql.md 8)
	Env          api.Env
	Rects        []svgSpan
	Ticks        []float64
	Note         string
	NoteClass    string
	Ranges       string // JSON of the spans, for the point picker
}

type svgSpan struct{ X, W float64 }

type backupRow struct {
	api.Backup
	Took       string
	TestJob    *api.Job // a restore test of this backup still running
	CanRestore bool
	CanDelete  bool   // the caller may delete it (deleteRole)
	CanCopy    bool   // a local copy only: it can be copied to S3
	Href       string // the row's panel
	Selected   bool
}

// kindTab is one of the buttons above a list: 전체 · 자동 · 수동.
type kindTab struct {
	Label string
	URL   string
	On    bool
	Count int
}

type backupsView struct {
	Kind      string    // "", auto or manual: the button pressed
	KindTabs  []kindTab // 전체 · 자동 · 수동
	CanBackup bool      // operator somewhere: the manual backup button
	PITRError string
	Bars      []pitrBar
	Axis      []string
	Facets    []facet
	Rows      []backupRow
	Shown     int
	Total     int
	More      string
	Errors    []string
	Now       time.Time
	Detail    *backupRow // the panel's backup (?sel=<id>)
	ListURL   string     // the panel's close link
}

func (s *Server) handleBackupsPage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	now := s.now()
	v := backupsView{Now: now}
	for _, e := range allEnvs {
		v.CanBackup = v.CanBackup || o.can(e, api.RoleOperator)
	}

	var infos []api.PITRInfo
	if err := s.apiGet(r, "/v1/pitr?days="+strconv.Itoa(pitrDays), &infos); err != nil {
		v.PITRError = err.Error()
		var ae *apiError
		if errors.As(err, &ae) {
			v.PITRError = ae.Msg
		}
	}
	since := now.Add(-pitrDays * 24 * time.Hour)
	span := now.Sub(since).Seconds()
	x := func(t time.Time) float64 {
		f := t.Sub(since).Seconds() / span * 1000
		return min(max(f, 0), 1000)
	}
	for _, in := range infos {
		bar := pitrBar{Host: in.Hostname, Env: in.Env, Engine: in.Engine}
		for _, rg := range in.Ranges {
			bar.Rects = append(bar.Rects, svgSpan{X: x(rg.From), W: max(x(rg.To)-x(rg.From), 2)})
		}
		for _, f := range in.Fulls {
			bar.Ticks = append(bar.Ticks, x(f))
		}
		switch {
		case in.Error != "":
			bar.Note, bar.NoteClass = in.Error, "t-bad"
		case len(in.Ranges) == 0 && len(in.Databases) > 0:
			bar.Note, bar.NoteClass = "모든 DB를 같은 시점으로 되돌릴 구간 없음 · 아래 DB별 막대", "muted"
		case len(in.Ranges) == 0:
			bar.Note, bar.NoteClass = "로그가 없어 전체 DB백업 시점으로만 DB복구", "muted"
		default:
			first, last := in.Ranges[0], in.Ranges[len(in.Ranges)-1]
			bar.Note = first.From.In(kstZone).Format("01-02 15:04") + " ~ " + shortDur(now.Sub(last.To)) + " 전"
			if now.Sub(last.To) > 15*time.Minute {
				bar.NoteClass = "t-warn"
			}
			if gaps := len(in.Ranges) - 1; gaps > 0 {
				g := in.Ranges[len(in.Ranges)-2].To
				bar.Note = fmt.Sprintf("빈 구간 %d · %s~%s · ", gaps, g.In(kstZone).Format("01-02 15:04"),
					in.Ranges[len(in.Ranges)-1].From.In(kstZone).Format("01-02 15:04")) + bar.Note
				bar.NoteClass = "t-bad"
			}
		}
		b, _ := json.Marshal(in.Ranges)
		bar.Ranges = string(b)
		v.Bars = append(v.Bars, bar)
		for _, d := range in.Databases {
			db := pitrBar{Host: in.Hostname, Env: in.Env, Engine: in.Engine, DB: d.Name}
			for _, rg := range d.Ranges {
				db.Rects = append(db.Rects, svgSpan{X: x(rg.From), W: max(x(rg.To)-x(rg.From), 2)})
			}
			db.Ticks = bar.Ticks
			if len(d.Ranges) == 0 {
				db.Note, db.NoteClass = "로그 사슬 없음", "t-warn"
			} else {
				db.Note, db.NoteClass = "~ "+shortDur(now.Sub(d.Ranges[len(d.Ranges)-1].To))+" 전", "muted"
			}
			v.Bars = append(v.Bars, db)
		}
	}
	for i := 0; i <= 4; i++ {
		t := since.Add(time.Duration(i) * now.Sub(since) / 4)
		if i == 4 {
			v.Axis = append(v.Axis, "지금")
		} else {
			v.Axis = append(v.Axis, t.In(kstZone).Format("01-02"))
		}
	}

	// the list
	limit := 200
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 2000 {
		limit = n
	}
	var all []api.Backup
	if err := s.apiGet(r, "/v1/backups?limit=2000", &all); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	var jobs []api.Job
	_ = s.apiGet(r, "/v1/jobs?limit=500", &jobs)
	testing := map[string]*api.Job{}
	for i, j := range jobs {
		if j.Type == "restore_test" && !j.State.Terminal() {
			var p api.RestoreTestParams
			if json.Unmarshal(j.Params, &p) == nil && p.BackupID != "" {
				testing[p.BackupID] = &jobs[i]
			}
		}
	}
	sel := map[string]map[string]bool{}
	for _, k := range []string{"host", "status", "env", "engine", "kind", "location"} {
		for _, val := range q[k] {
			if sel[k] == nil {
				sel[k] = map[string]bool{}
			}
			sel[k][val] = true
		}
	}
	val := func(b api.Backup, k string) string {
		switch k {
		case "host":
			return b.Manifest.Hostname
		case "status":
			return b.Status
		case "env":
			return string(b.Manifest.Env)
		case "kind":
			return b.Manifest.KindOf()
		case "location":
			if b.Status == api.BackupDeleted {
				return "none"
			}
			return b.Manifest.LocationOf()
		}
		return b.Manifest.Engine
	}
	match := func(b api.Backup, skip string) bool {
		for k, m := range sel {
			if k != skip && len(m) > 0 && !m[val(b, k)] {
				return false
			}
		}
		return true
	}
	// the kind is a button above the list, not a facet (one at a time)
	v.Kind = q.Get("kind")
	if v.Kind != api.BackupAuto && v.Kind != api.BackupManual {
		v.Kind = ""
	}
	delete(sel, "kind")
	if v.Kind != "" {
		sel["kind"] = map[string]bool{v.Kind: true}
	}
	for _, kt := range []struct{ kind, label string }{{"", "전체"}, {api.BackupAuto, "자동"}, {api.BackupManual, "수동"}} {
		qq := cloneValues(q)
		qq.Del("limit")
		qq.Del("kind")
		if kt.kind != "" {
			qq.Set("kind", kt.kind)
		}
		u := "/backups"
		if e := qq.Encode(); e != "" {
			u += "?" + e
		}
		t := kindTab{Label: kt.label, URL: u, On: v.Kind == kt.kind}
		for _, b := range all {
			if match(b, "kind") && (kt.kind == "" || b.Manifest.KindOf() == kt.kind) {
				t.Count++
			}
		}
		v.KindTabs = append(v.KindTabs, t)
	}
	for _, fd := range []struct{ key, label string }{{"location", "위치"}, {"status", "상태"}, {"env", "env"}, {"engine", "엔진"}, {"host", "서버"}} {
		counts := map[string]int{}
		seen := map[string]bool{}
		for _, b := range all {
			seen[val(b, fd.key)] = true
			if match(b, fd.key) {
				counts[val(b, fd.key)]++
			}
		}
		var keys []string
		for k := range seen {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fc := facet{Key: fd.key, Label: fd.label}
		for _, k := range keys {
			cls := ""
			if k == api.BackupFailed {
				cls = "t-bad"
			}
			label := k
			if fd.key == "status" || fd.key == "kind" || fd.key == "location" {
				label = backupKo(k)
			}
			if fd.key == "engine" {
				label = engineName(k)
			}
			fc.Values = append(fc.Values, facetValue{Value: k, Label: label, Class: cls, Count: counts[k],
				Checked: sel[fd.key][k] || len(sel[fd.key]) == 0})
		}
		v.Facets = append(v.Facets, fc)
	}
	v.Total = len(all)
	rowURL, list := panelLinks("/backups", q)
	v.ListURL = list
	pick := q.Get("sel")
	for _, b := range all {
		if !match(b, "") && b.ID != pick {
			continue
		}
		row := backupRow{Backup: b, TestJob: testing[b.ID], Href: rowURL(b.ID), Selected: b.ID == pick,
			CanRestore: b.Status == api.BackupOK && o.can(b.Manifest.Env, api.RoleOperator),
			CanDelete:  b.Status != api.BackupDeleted && o.can(b.Manifest.Env, deleteRole(b)),
			CanCopy:    b.Status == api.BackupOK && b.Manifest.LocationOf() == api.LocationLocal && o.can(b.Manifest.Env, api.RoleOperator)}
		if b.Status == api.BackupOK {
			row.Took = longDur(b.Manifest.FinishedAt.Sub(b.Manifest.StartedAt))
		}
		if row.Selected {
			d := row
			v.Detail = &d
		}
		if !match(b, "") {
			continue // the selected backup, filtered out of the list: only its panel
		}
		v.Shown++
		if len(v.Rows) < limit {
			v.Rows = append(v.Rows, row)
		}
	}
	if v.Shown > len(v.Rows) {
		qq := cloneValues(q)
		qq.Set("limit", strconv.Itoa(limit*2))
		v.More = "/backups?" + qq.Encode()
	}
	s.render(w, http.StatusOK, "layout", "backups", s.appPage(r, "/backups", v))
}
