package server

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// The server page (docs/webui.md 6.1): every visible agent with its problems and features,
// facet filters with counts, a key:value search, grouping and bulk actions.

const (
	backupLateAfter = 26 * time.Hour // a daily backup plus slack
	certWarnBefore  = 30 * 24 * time.Hour
)

// Problem keys (facet values).
const (
	probOffline  = "offline"
	probCert     = "cert"
	probBackup   = "backup"
	probUpdate   = "update"
	probExporter = "exporter"
	probJob      = "job"
)

var problemLabels = map[string]string{
	probOffline: "오프라인", probCert: "인증서 30일 이내", probBackup: "DB백업 늦음",
	probUpdate: "업데이트 있음", probExporter: "exporter 멈춤", probJob: "최근 Job 실패",
}

var problemOrder = []string{probOffline, probBackup, probCert, probExporter, probJob, probUpdate}

type chip struct {
	Text, Class, Title string
}

type serverRow struct {
	Host, OS, Address string
	Env               api.Env
	LastSeen          time.Time
	Offline           bool
	EngineStopped     bool // stopped on purpose by a server change
	AgentVersion      string
	AgentLatest       bool
	EngineUpdate      string   // "mysql → 8.4.5" when the repository has a newer build
	ToolUpdates       []string // "mysql-shell → 9.1.0", "node_exporter → 1.9.1"
	Engine            string   // engine of the first instance, "" when none
	EngineLabel       string   // "mysql 8.4.13"
	EngineVer         string   // "8.4.13"
	Problems          []chip
	Features          []chip
	Available         []chip // installable tools and exporters
	ProblemKeys       map[string]bool
	BackupFacet       string // ok, late, off, none
	LastBackup        *api.Backup
	LastBackupFailed  bool
	ActiveJob         *api.Job
	ActiveProgress    int // percent, -1 unknown
	FailedJob         *api.Job
	CanOperate        bool
	Verified          bool      // a backup of the host passed a restore test
	Packages          []pkgCell // the package view, one per packageColumns
}

// facetValue is one checkbox of a facet.
type facetValue struct {
	Value, Label, Class string
	Count               int
	Checked             bool
}

type facet struct {
	Key, Label string
	Values     []facetValue
}

type serverGroup struct {
	Label string
	Rows  []serverRow
}

type serversView struct {
	Total, Shown      int
	Facets            []facet
	Groups            []serverGroup
	Query             string
	Group             string
	Per, Page, Pages  int
	PrevURL, NextURL  string
	CSVURL            string
	UpdateCount       int
	EngineUpdates     []string // "mysql → 8.4.5 3대"
	AgentLatest       string
	AgentOld          int
	ProblemCount      int
	ProblemSummary    string
	ProblemURL        string
	BackupOK, BackupN int
	Verified          int
	BackupNote        string
	DonutDash         string
	CanOperate        bool
	Errors            []string
	Now               time.Time
	// the package view (docs/package-view.md 3)
	Packages               bool
	PkgColumns             []pkgColumn
	PkgGroups              []pkgGroup
	PkgStates              []struct{ Value, Label string }
	Pkg, Pst               string
	StatusURL, PackagesURL string
}

func (s *Server) serverRows(r *http.Request) ([]serverRow, string, []string) {
	d := s.load(r, true, true, true)
	o := opFrom(r)
	now := s.now()
	latest := latestAgentVersion(d.Agents)

	lastBackup := map[string]*api.Backup{}
	verified := map[string]bool{}
	for i := range d.Backups {
		b := &d.Backups[i]
		h := b.Manifest.Hostname
		if b.Status == api.BackupDeleted {
			continue
		}
		if lastBackup[h] == nil {
			lastBackup[h] = b
		}
		if b.VerifiedAt != nil {
			verified[h] = true
		}
	}
	activeJob := map[string]*api.Job{}
	lastJob := map[string]*api.Job{}
	for i := range d.Jobs { // newest first
		j := &d.Jobs[i]
		if lastJob[j.Hostname] == nil {
			lastJob[j.Hostname] = j
		}
		if !j.State.Terminal() && activeJob[j.Hostname] == nil {
			activeJob[j.Hostname] = j
		}
	}

	rows := make([]serverRow, 0, len(d.Agents))
	for _, a := range d.Agents {
		row := serverRow{Host: a.Hostname, Env: a.Env, OS: shortOS(a), Address: a.Address, LastSeen: a.LastSeen,
			AgentVersion: a.AgentVersion, ProblemKeys: map[string]bool{}, ActiveProgress: -1,
			CanOperate: o.can(a.Env, api.RoleOperator)}
		// the newest agent: the controller's release, the fleet's, or what the host's repository has
		agentLatest := agentNewest(a, latest)
		row.AgentLatest = agentLatest == "" || a.AgentVersion == "" || pkgmgr.Vercmp(a.AgentVersion, agentLatest) >= 0
		add := func(key string, c chip) {
			row.ProblemKeys[key] = true
			row.Problems = append(row.Problems, c)
		}
		if a.OfflineSince != nil {
			row.Offline = true
			add(probOffline, chip{Text: "오프라인 " + shortDur(now.Sub(a.LastSeen)), Class: "bad"})
		}
		if left := a.CertNotAfter.Sub(now); !a.CertNotAfter.IsZero() && left < certWarnBefore {
			add(probCert, chip{Text: fmt.Sprintf("인증서 %d일 남음", int(left.Hours()/24)), Class: "warn"})
		}
		if !row.AgentLatest {
			add(probUpdate, chip{Text: "agent " + a.AgentVersion + " → " + agentLatest, Class: "warn", Title: "agent " + agentLatest + " 있음 · 설치됨 " + a.AgentVersion})
		}
		inv := a.Inventory
		if inv != nil {
			for _, in := range inv.Instances {
				if row.Engine == "" {
					row.Engine, row.EngineLabel, row.EngineVer = in.Engine, in.Engine+" "+shortEVR(in.Version), shortEVR(in.Version)
				}
				// an engine update within the installed major (the agent looks it up every 6h)
				if p := packageOf(inv, in.Engine); p != nil && p.Latest != "" && pkgmgr.Vercmp(p.EVR, p.Latest) < 0 {
					row.EngineUpdate = in.Engine + " → " + shortEVR(p.Latest)
					add(probUpdate, chip{Text: in.Engine + " " + shortEVR(p.EVR) + " → " + shortEVR(p.Latest), Class: "warn",
						Title: "저장소 최신 " + p.Latest + " · 설치됨 " + p.EVR})
				}
				// the first instance has its own column; others and a stopped one show here
				if row.EngineLabel != in.Engine+" "+shortEVR(in.Version) {
					row.Features = append(row.Features, chip{Text: in.Engine + " " + shortEVR(in.Version)})
				}
				switch {
				case in.Stopped:
					row.EngineStopped = true
					row.Features = append(row.Features, chip{Text: in.Engine + " 중지됨", Class: "off", Title: "서버 수정으로 중지함: DB백업·알림 없음"})
				case !in.Active:
					row.Features = append(row.Features, chip{Text: in.Engine + " 멈춤", Class: "warn", Title: "서비스가 멈춰 있음"})
				}
				if in.Binlog {
					row.Features = append(row.Features, chip{Text: "binlog"})
				}
			}
			// tools that came with the engines (tool_update)
			for _, t := range catalog.Tools {
				if p := packageOf(inv, t.Package); p != nil && p.Latest != "" && pkgmgr.Vercmp(p.EVR, p.Latest) < 0 {
					row.ToolUpdates = append(row.ToolUpdates, t.Package+" → "+shortEVR(p.Latest))
					add(probUpdate, chip{Text: t.Package + " " + shortEVR(p.EVR) + " → " + shortEVR(p.Latest), Class: "warn",
						Title: "저장소 최신 " + p.Latest + " · 설치됨 " + p.EVR})
				}
			}
			for _, e := range inv.Exporters {
				// a newer build in the exporter's repository (exporter_update); its chip also
				// says the exporter is there, so the plain one is left out
				update := false
				if x, ok := catalog.ExporterByName(e.Name); ok {
					if p := packageOf(inv, x.Package); p != nil && p.Latest != "" && pkgmgr.Vercmp(p.EVR, p.Latest) < 0 {
						row.ToolUpdates = append(row.ToolUpdates, e.Name+" → "+shortEVR(p.Latest))
						add(probUpdate, chip{Text: e.Name + " " + shortEVR(p.EVR) + " → " + shortEVR(p.Latest), Class: "warn",
							Title: "저장소 최신 " + p.Latest + " · 설치됨 " + p.EVR})
						update = true
					}
				}
				if e.Stopped {
					row.Features = append(row.Features, chip{Text: e.Name + " 중지됨", Class: "off", Title: "서버 수정으로 중지함: 수집·알림 없음"})
					continue
				}
				if e.Enabled && !e.Active {
					add(probExporter, chip{Text: e.Name + " 멈춤", Class: "bad"})
					continue
				}
				if !update {
					row.Features = append(row.Features, chip{Text: e.Name})
				}
			}
			// tools and exporters the host could have: in the repository, not installed (own column)
			for _, av := range inv.Available {
				name := av.Name
				for _, x := range catalog.Exporters {
					if x.Package == av.Name {
						name = x.Name
					}
				}
				row.Available = append(row.Available, chip{Text: name, Class: "avail",
					Title: name + " " + shortEVR(av.Latest) + " 설치 가능 (" + av.Repo + " 저장소 " + av.Latest + ")"})
			}
		}
		// backup: only hosts with an engine are expected to have one
		row.BackupFacet = "none"
		if row.Engine != "" {
			pol, err := s.effectivePolicy(r.Context(), a.Env, a.Hostname, row.Engine)
			switch {
			case err == nil && !pol.Enabled:
				row.BackupFacet = "off"
				row.Features = append(row.Features, chip{Text: "DB백업 끔"})
			case row.EngineStopped: // no backups while stopped on purpose
				row.BackupFacet = "off"
			default:
				b := lastOK(d.Backups, a.Hostname)
				switch {
				case b == nil:
					row.BackupFacet = "late"
					add(probBackup, chip{Text: "DB백업 없음", Class: "warn"})
				case now.Sub(b.Manifest.StartedAt) > backupLateAfter:
					row.BackupFacet = "late"
					add(probBackup, chip{Text: "DB백업 " + shortDur(now.Sub(b.Manifest.StartedAt)) + " 전", Class: "warn"})
				default:
					row.BackupFacet = "ok"
				}
			}
		}
		row.LastBackup = lastBackup[a.Hostname]
		row.Verified = verified[a.Hostname]
		row.LastBackupFailed = row.LastBackup != nil && row.LastBackup.Status == api.BackupFailed
		if j := activeJob[a.Hostname]; j != nil {
			row.ActiveJob = j
			var det api.JobDetail
			if err := s.apiGet(r, "/v1/jobs/"+url.PathEscape(j.ID), &det); err == nil {
				row.ActiveProgress = jobProgress(det.Events)
			}
		} else if j := lastJob[a.Hostname]; j != nil && (j.State == api.JobFailed || j.State == api.JobRolledBack) {
			row.FailedJob = j
			add(probJob, chip{Text: j.Type + " 실패", Class: "bad"})
		}
		row.Packages = packageCells(a, row.CanOperate)
		for i, c := range row.Packages {
			if c.Key == catalog.AgentPackage {
				row.Packages[i] = agentCellUpdate(c, a.AgentVersion, agentLatest)
			}
		}
		sort.SliceStable(row.Problems, func(i, k int) bool {
			return row.Problems[i].Class == "bad" && row.Problems[k].Class != "bad"
		})
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, k int) bool {
		if envRank(rows[i].Env) != envRank(rows[k].Env) {
			return envRank(rows[i].Env) < envRank(rows[k].Env)
		}
		return rows[i].Host < rows[k].Host
	})
	return rows, latest, d.Errors
}

func lastOK(bs []api.Backup, host string) *api.Backup {
	for i := range bs {
		if bs[i].Manifest.Hostname == host && bs[i].Status == api.BackupOK {
			return &bs[i]
		}
	}
	return nil
}

func envRank(e api.Env) int {
	switch e {
	case api.EnvProd:
		return 0
	case api.EnvStg:
		return 1
	}
	return 2
}

// latestAgentVersion is the newest of the controller's release and the agents' versions.
func latestAgentVersion(agents []api.Agent) string {
	latest := ""
	if v := buildinfo.Version; !strings.Contains(v, "dev") {
		latest = v
	}
	for _, a := range agents {
		if a.AgentVersion != "" && !strings.Contains(a.AgentVersion, "dev") && (latest == "" || pkgmgr.Vercmp(a.AgentVersion, latest) > 0) {
			latest = a.AgentVersion
		}
	}
	return latest
}

func jobProgress(ev []api.JobEvent) int {
	for i := len(ev) - 1; i >= 0; i-- {
		if ev[i].Progress > 0 {
			return int(ev[i].Progress * 100)
		}
	}
	return -1
}

func shortOS(a api.Agent) string {
	if a.Inventory != nil && a.Inventory.OSRelease != "" {
		v := a.Inventory.OSRelease
		switch {
		case strings.HasPrefix(v, "Amazon Linux 2023"):
			return "AL2023"
		case strings.HasPrefix(v, "Amazon Linux 2"):
			return "AL2"
		}
		v = strings.Replace(v, "Rocky Linux", "Rocky", 1)
		if i := strings.Index(v, " ("); i > 0 {
			v = v[:i]
		}
		return v
	}
	return a.OS
}

// shortEVR drops the epoch and the release: 8.4.13-1.DBA.amzn2023 → 8.4.13.
func shortEVR(evr string) string {
	if i := strings.IndexByte(evr, ':'); i >= 0 {
		evr = evr[i+1:]
	}
	if i := strings.IndexByte(evr, '-'); i >= 0 {
		evr = evr[:i]
	}
	return evr
}

func shortDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d초", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d분", int(d.Minutes()))
	case d < 72*time.Hour:
		return fmt.Sprintf("%d시간", int(d.Hours()))
	}
	return fmt.Sprintf("%d일", int(d.Hours()/24))
}

// ---------- filtering ----------

type serverFilter struct {
	sel   map[string]map[string]bool // facet → selected values
	query string
	terms []searchTerm
	// the package view's filter: package column and state (docs/package-view.md 3)
	pkg, pst string
}

type searchTerm struct{ key, val string }

func parseServerFilter(q url.Values) serverFilter {
	f := serverFilter{sel: map[string]map[string]bool{}, query: strings.TrimSpace(q.Get("q")), pkg: q.Get("pkg"), pst: q.Get("pst")}
	for _, k := range []string{"status", "env", "engine", "agent", "backup", "problem"} {
		for _, v := range q[k] {
			if f.sel[k] == nil {
				f.sel[k] = map[string]bool{}
			}
			f.sel[k][v] = true
		}
	}
	for _, t := range strings.Fields(f.query) {
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			k, v = "", t
		}
		f.terms = append(f.terms, searchTerm{strings.ToLower(k), v})
	}
	return f
}

func facetValueOf(row serverRow, key string) []string {
	switch key {
	case "status":
		if row.Offline {
			return []string{"offline"}
		}
		return []string{"online"}
	case "env":
		return []string{string(row.Env)}
	case "engine":
		if row.EngineLabel == "" {
			return []string{"none"}
		}
		return []string{row.EngineLabel}
	case "agent":
		return []string{row.AgentVersion}
	case "backup":
		return []string{row.BackupFacet}
	case "problem":
		var out []string
		for k := range row.ProblemKeys {
			out = append(out, k)
		}
		return out
	}
	return nil
}

// match applies every facet but skip (for counting that facet's values) and the search.
func (f serverFilter) match(row serverRow, skip string) bool {
	for key, sel := range f.sel {
		if key == skip || len(sel) == 0 {
			continue
		}
		hit := false
		for _, v := range facetValueOf(row, key) {
			if sel[v] {
				hit = true
			}
		}
		if !hit {
			return false
		}
	}
	for _, t := range f.terms {
		if !t.match(row) {
			return false
		}
	}
	if f.pkg != "" && f.pst != "" {
		return cellOf(row, f.pkg).is(f.pst)
	}
	return true
}

func glob(pattern, s string) bool {
	if !strings.ContainsAny(pattern, "*?[") {
		return strings.Contains(strings.ToLower(s), strings.ToLower(pattern))
	}
	ok, _ := path.Match(strings.ToLower(pattern), strings.ToLower(s))
	return ok
}

func (t searchTerm) match(row serverRow) bool {
	switch t.key {
	case "", "host":
		return glob(t.val, row.Host)
	case "env":
		return strings.EqualFold(t.val, string(row.Env))
	case "engine":
		return strings.EqualFold(t.val, row.Engine)
	case "version":
		if row.Engine == "" {
			return false
		}
		ver := strings.TrimPrefix(row.EngineLabel, row.Engine+" ")
		if strings.ContainsAny(t.val, "*?[") {
			ok, _ := path.Match(t.val, ver)
			return ok
		}
		return ver == t.val || strings.HasPrefix(ver, t.val+".")
	case "agent":
		return glob(t.val, row.AgentVersion)
	case "status":
		return (t.val == "offline") == row.Offline
	case "problem":
		return row.ProblemKeys[t.val]
	case "os":
		return glob(t.val, row.OS)
	}
	return false
}

// ---------- page ----------

func (s *Server) serversView(r *http.Request) (serversView, []serverRow) {
	rows, latest, errs := s.serverRows(r)
	q := r.URL.Query()
	f := parseServerFilter(q)
	o := opFrom(r)
	v := serversView{Total: len(rows), Query: f.query, Group: q.Get("group"), AgentLatest: latest, Errors: errs, Now: s.now(),
		Packages: q.Get("view") == "packages", PkgColumns: packageColumns(), Pkg: f.pkg, Pst: f.pst}
	views := cloneValues(q)
	views.Del("page")
	views.Del("view")
	v.StatusURL = "/servers?" + views.Encode()
	views.Set("view", "packages")
	v.PackagesURL = "/servers?" + views.Encode()
	v.PkgStates = cellStateLabels
	for _, c := range v.PkgColumns {
		if n := len(v.PkgGroups); n > 0 && v.PkgGroups[n-1].Label == c.Group {
			v.PkgGroups[n-1].Span++
		} else {
			v.PkgGroups = append(v.PkgGroups, pkgGroup{Label: c.Group, Span: 1})
		}
	}
	for _, e := range allEnvs {
		if o.can(e, api.RoleOperator) {
			v.CanOperate = true
		}
	}

	// facets, with counts under the other facets' selection
	type def struct {
		key, label string
		values     func() []facetValue
	}
	distinct := func(key string, label func(string) (string, string)) func() []facetValue {
		return func() []facetValue {
			seen := map[string]bool{}
			var out []facetValue
			for _, row := range rows {
				for _, val := range facetValueOf(row, key) {
					if !seen[val] {
						seen[val] = true
						l, c := label(val)
						out = append(out, facetValue{Value: val, Label: l, Class: c})
					}
				}
			}
			sort.Slice(out, func(i, k int) bool { return out[i].Value > out[k].Value })
			return out
		}
	}
	fixed := func(vals ...facetValue) func() []facetValue { return func() []facetValue { return vals } }
	defs := []def{
		{"status", "상태", fixed(facetValue{Value: "online", Label: "온라인"}, facetValue{Value: "offline", Label: "오프라인", Class: "t-bad"})},
		{"env", "env", fixed(facetValue{Value: "prod", Label: "prod"}, facetValue{Value: "stg", Label: "stg"}, facetValue{Value: "dev", Label: "dev"})},
		{"engine", "엔진", distinct("engine", func(v string) (string, string) {
			if v == "none" {
				return "없음", ""
			}
			return v, ""
		})},
		{"agent", "agent 버전", distinct("agent", func(v string) (string, string) {
			if latest != "" && v != "" && pkgmgr.Vercmp(v, latest) < 0 {
				return v, "t-warn"
			}
			return v + " (최신)", ""
		})},
		{"backup", "DB백업", fixed(facetValue{Value: "ok", Label: "26시간 안 성공"}, facetValue{Value: "late", Label: "늦음·없음", Class: "t-warn"},
			facetValue{Value: "off", Label: "정책 끔"}, facetValue{Value: "none", Label: "엔진 없음"})},
	}
	var probVals []facetValue
	for _, k := range problemOrder {
		probVals = append(probVals, facetValue{Value: k, Label: problemLabels[k]})
	}
	defs = append(defs, def{"problem", "문제", fixed(probVals...)})
	for _, d := range defs {
		fc := facet{Key: d.key, Label: d.label}
		for _, fv := range d.values() {
			for _, row := range rows {
				if !f.match(row, d.key) {
					continue
				}
				for _, val := range facetValueOf(row, d.key) {
					if val == fv.Value {
						fv.Count++
					}
				}
			}
			// an unfiltered facet shows every box checked, except problems (they narrow)
			fv.Checked = f.sel[d.key][fv.Value] || (len(f.sel[d.key]) == 0 && d.key != "problem")
			if fv.Count == 0 && !fv.Checked && d.key != "problem" && d.key != "status" && d.key != "env" {
				continue
			}
			fc.Values = append(fc.Values, fv)
		}
		v.Facets = append(v.Facets, fc)
	}

	// cards
	probCount := map[string]int{}
	engineUpd := map[string]int{}
	for _, row := range rows {
		if row.EngineUpdate != "" {
			engineUpd[row.EngineUpdate]++
		}
		for _, t := range row.ToolUpdates {
			engineUpd[t]++
		}
		if !row.AgentLatest {
			v.AgentOld++
		}
		if len(row.ProblemKeys) > 0 && !(len(row.ProblemKeys) == 1 && row.ProblemKeys[probUpdate]) {
			v.ProblemCount++
		}
		for k := range row.ProblemKeys {
			probCount[k]++
		}
		if row.BackupFacet == "ok" || row.BackupFacet == "late" {
			v.BackupN++
			if row.BackupFacet == "ok" {
				v.BackupOK++
			}
		}
	}
	v.UpdateCount = probCount[probUpdate]
	for k, n := range engineUpd {
		v.EngineUpdates = append(v.EngineUpdates, fmt.Sprintf("%s %d대", k, n))
	}
	sort.Strings(v.EngineUpdates)
	var parts []string
	pq := url.Values{}
	for _, k := range problemOrder {
		if k == probUpdate || probCount[k] == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %d", problemLabels[k], probCount[k]))
		pq.Add("problem", k)
	}
	v.ProblemSummary = strings.Join(parts, " · ")
	v.ProblemURL = "/servers?" + pq.Encode()
	for _, row := range rows {
		if row.BackupFacet == "late" && v.BackupNote == "" {
			if row.LastBackup == nil {
				v.BackupNote = row.Host + " DB백업 없음"
			} else {
				v.BackupNote = row.Host + " DB백업이 " + shortDur(v.Now.Sub(row.LastBackup.Manifest.StartedAt)) + " 전"
			}
		}
		if row.Verified {
			v.Verified++
		}
	}
	const circ = 87.96 // 2πr, r=14
	if v.BackupN > 0 {
		v.DonutDash = fmt.Sprintf("%.1f %.1f", circ*float64(v.BackupOK)/float64(v.BackupN), circ)
	} else {
		v.DonutDash = "0 88"
	}

	var shown []serverRow
	for _, row := range rows {
		if f.match(row, "") {
			shown = append(shown, row)
		}
	}
	v.Shown = len(shown)

	// paging
	v.Per, _ = strconv.Atoi(q.Get("per"))
	if v.Per != 25 && v.Per != 50 && v.Per != 200 {
		v.Per = 100
	}
	v.Pages = max(1, (len(shown)+v.Per-1)/v.Per)
	v.Page, _ = strconv.Atoi(q.Get("page"))
	v.Page = min(max(v.Page, 1), v.Pages)
	pageURL := func(p int) string {
		qq := cloneValues(q)
		qq.Set("page", strconv.Itoa(p))
		return "/servers?" + qq.Encode()
	}
	if v.Page > 1 {
		v.PrevURL = pageURL(v.Page - 1)
	}
	if v.Page < v.Pages {
		v.NextURL = pageURL(v.Page + 1)
	}
	csvq := cloneValues(q)
	csvq.Del("page")
	v.CSVURL = "/servers.csv?" + csvq.Encode()
	pageRows := shown[min((v.Page-1)*v.Per, len(shown)):min(v.Page*v.Per, len(shown))]

	// grouping
	groupKey := func(row serverRow) string {
		switch v.Group {
		case "env":
			return string(row.Env)
		case "engine":
			if row.EngineLabel == "" {
				return "엔진 없음"
			}
			return row.EngineLabel
		case "agent":
			return "agent " + row.AgentVersion
		}
		return ""
	}
	idx := map[string]int{}
	for _, row := range pageRows {
		k := groupKey(row)
		i, ok := idx[k]
		if !ok {
			i = len(v.Groups)
			idx[k] = i
			v.Groups = append(v.Groups, serverGroup{Label: k})
		}
		v.Groups[i].Rows = append(v.Groups[i].Rows, row)
	}
	return v, shown
}

func cloneValues(q url.Values) url.Values {
	out := url.Values{}
	for k, vs := range q {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func (s *Server) handleServersPage(w http.ResponseWriter, r *http.Request) {
	v, _ := s.serversView(r)
	s.render(w, http.StatusOK, "layout", "servers", s.appPage(r, "/servers", v))
}

// handleServersCSV is the server list as CSV, with the page's filters (6.1).
func (s *Server) handleServersCSV(w http.ResponseWriter, r *http.Request) {
	_, rows := s.serversView(r)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="servers-`+s.now().In(kstZone).Format("20060102-1504")+`.csv"`)
	_, _ = w.Write([]byte("\xef\xbb\xbf")) // Excel reads UTF-8 with a BOM
	cw := csv.NewWriter(w)
	head := []string{"host", "env", "os", "address", "status", "agent_version", "engine", "problems", "last_backup_kst", "last_backup_status", "last_seen_kst"}
	for _, c := range packageColumns() {
		head = append(head, "pkg_"+c.Key)
	}
	_ = cw.Write(head)
	for _, row := range rows {
		var probs []string
		for _, c := range row.Problems {
			probs = append(probs, c.Text)
		}
		status, lb, lbs := "online", "", ""
		if row.Offline {
			status = "offline"
		}
		if row.LastBackup != nil {
			lb, lbs = row.LastBackup.Manifest.StartedAt.In(kstZone).Format("2006-01-02 15:04"), row.LastBackup.Status
		}
		rec := []string{csvSafe(row.Host), string(row.Env), csvSafe(row.OS), row.Address, status, csvSafe(row.AgentVersion),
			csvSafe(row.EngineLabel), csvSafe(strings.Join(probs, "; ")), lb, lbs, row.LastSeen.In(kstZone).Format("2006-01-02 15:04:05")}
		for _, c := range row.Packages {
			rec = append(rec, csvSafe(c.CSV()))
		}
		_ = cw.Write(rec)
	}
	cw.Flush()
}

// csvSafe keeps spreadsheet programs from running a cell as a formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// packageOf finds an installed package in an inventory.
func packageOf(inv *api.Inventory, name string) *api.InstalledPackage {
	if inv == nil {
		return nil
	}
	for i := range inv.Packages {
		if inv.Packages[i].Name == name {
			return &inv.Packages[i]
		}
	}
	return nil
}
