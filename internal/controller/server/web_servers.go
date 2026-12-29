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
	probRepl     = "repl"
)

var problemLabels = map[string]string{
	probOffline: "오프라인", probCert: "인증서 30일 이내", probBackup: "DB백업 늦음",
	probUpdate: "업데이트 있음", probExporter: "exporter 멈춤", probJob: "최근 실행 실패", probRepl: "복제 이상",
}

var problemOrder = []string{probOffline, probRepl, probBackup, probCert, probExporter, probJob, probUpdate}

type chip struct {
	Text, Class, Title string
}

// engineLine is one engine instance in the engine cell, with what concerns it: stopped,
// down, binlog, replication.
type engineLine struct {
	Engine, Ver string
	Chips       []chip
}

// backupLine is one engine's last DB backup in the backup cell, with its policy off or late.
type backupLine struct {
	Engine string
	Last   *api.Backup // the newest, failed or not
	Chips  []chip
}

// EngineList is the engines of the row, each once, for the bulk actions: "mysql,mongodb".
func (r serverRow) EngineList() string {
	var out []string
	seen := map[string]bool{}
	for _, l := range r.Engines {
		if !seen[l.Engine] {
			seen[l.Engine] = true
			out = append(out, l.Engine)
		}
	}
	return strings.Join(out, ",")
}

// engineLabels is "mysql 8.4.13" for each engine line, with the engine named as on the screens.
func (r serverRow) engineLabels() []string {
	var out []string
	for _, l := range r.Engines {
		out = append(out, engineName(l.Engine)+" "+l.Ver)
	}
	return out
}

// backupFacetRank orders the backup facet values of a host's engines: the worst one counts.
var backupFacetRank = map[string]int{"none": 0, "off": 1, "ok": 2, "late": 3}

type serverRow struct {
	Host, OS, Address string
	Env               api.Env
	LastSeen          time.Time
	Offline           bool
	EngineStopped     bool // stopped on purpose by a server change
	AgentVersion      string
	AgentShown        string // the cell's version: the installed rpm's, else the running agent's
	AgentLatest       bool
	EngineUpdate      string   // "mysql → 8.4.5" when the repository has a newer build
	ToolUpdates       []string // "mysql-shell → 9.1.0", "node_exporter → 1.9.1"
	Engine            string   // engine of the first instance, "" when none
	EngineLabel       string   // "mysql 8.4.13"
	EngineVer         string   // "8.4.13"
	Problems          []chip   // every problem: facets and the CSV; the page shows each in its cell
	SeenChips         []chip   // offline, in the last contact cell
	AgentChips        []chip   // certificate, newer agent, in the agent cell
	Engines           []engineLine
	Installed         []chip       // tools and exporters, and package updates (설치됨)
	Backups           []backupLine // one per engine the agent backs up
	ProblemKeys       map[string]bool
	ProblemsBy        map[string][]chip // Problems by kind: the 확인할 것 page
	BackupFacet       string            // ok, late, off, none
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
	Total, Shown     int
	Facets           []facet
	Groups           []serverGroup
	Query            string
	Group            string
	Per, Page, Pages int
	PrevURL, NextURL string
	CSVURL           string
	AgentLatest      string
	ProblemURL       string
	CanOperate       bool
	Errors           []string
	Now              time.Time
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

	lastBackup := map[string]*api.Backup{}       // by host
	lastEngineBackup := map[string]*api.Backup{} // by host/engine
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
		if k := h + "/" + b.Manifest.Engine; lastEngineBackup[k] == nil {
			lastEngineBackup[k] = b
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
			AgentVersion: a.AgentVersion, ProblemKeys: map[string]bool{}, ProblemsBy: map[string][]chip{}, ActiveProgress: -1,
			CanOperate: o.can(a.Env, api.RoleOperator)}
		// the newest agent: the controller's release, the fleet's, or what the host's repository has
		agentLatest := agentNewest(a, latest)
		row.AgentLatest = agentLatest == "" || a.AgentVersion == "" || pkgmgr.Vercmp(a.AgentVersion, agentLatest) >= 0
		// add records a problem (facets, CSV) and shows it in the cell it concerns (to; nil when
		// the cell shows it its own way)
		add := func(key string, c chip, to *[]chip) {
			row.ProblemKeys[key] = true
			row.Problems = append(row.Problems, c)
			row.ProblemsBy[key] = append(row.ProblemsBy[key], c)
			if to != nil {
				*to = append(*to, c)
			}
		}
		if a.OfflineSince != nil {
			row.Offline = true
			add(probOffline, chip{Text: "오프라인 " + shortDur(now.Sub(a.LastSeen)), Class: "bad"}, &row.SeenChips)
		}
		if left := a.CertNotAfter.Sub(now); !a.CertNotAfter.IsZero() && left < certWarnBefore {
			add(probCert, chip{Text: fmt.Sprintf("인증서 %d일 남음", int(left.Hours()/24)), Class: "warn"}, &row.AgentChips)
		}
		if !row.AgentLatest {
			title := "agent " + agentLatest + " 있음 · 설치됨 " + a.AgentVersion
			add(probUpdate, chip{Text: "agent " + a.AgentVersion + " → " + agentLatest, Class: "warn", Title: title}, nil)
			row.AgentChips = append(row.AgentChips, chip{Text: "→ " + agentLatest, Class: "warn", Title: title})
		}
		row.AgentShown = a.AgentVersion
		if rpm := agentRPMVersion(a); rpm != "" {
			row.AgentShown = rpm
			if a.AgentVersion != "" && rpm != a.AgentVersion {
				row.AgentLatest = false // the version chip turns yellow
				row.AgentChips = append(row.AgentChips, chip{Text: "실행 " + a.AgentVersion, Class: "warn",
					Title: "설치된 rpm은 " + rpm + ", 실행 중인 agent는 " + a.AgentVersion + ": 바이너리를 rpm 없이 바꿨습니다. agent 업데이트로 맞춥니다"})
			}
		}
		stopped := map[string]bool{} // engines stopped on purpose: no backups expected
		inv := a.Inventory
		if inv != nil {
			for _, in := range inv.Instances {
				line := engineLine{Engine: in.Engine, Ver: shortEVR(in.Version)}
				if row.Engine == "" {
					row.Engine, row.EngineLabel, row.EngineVer = in.Engine, in.Engine+" "+shortEVR(in.Version), shortEVR(in.Version)
				}
				// an engine update within the installed major (the agent looks it up every 6h)
				if p := packageOf(inv, in.Engine); p != nil && p.Latest != "" && pkgmgr.Vercmp(p.EVR, p.Latest) < 0 {
					row.EngineUpdate = in.Engine + " → " + shortEVR(p.Latest)
					add(probUpdate, chip{Text: in.Engine + " " + shortEVR(p.EVR) + " → " + shortEVR(p.Latest), Class: "warn",
						Title: "저장소 최신 " + p.Latest + " · 설치됨 " + p.EVR}, &row.Installed)
				}
				switch {
				case in.Stopped:
					row.EngineStopped = true
					stopped[in.Engine] = true
					line.Chips = append(line.Chips, chip{Text: "중지됨", Class: "off", Title: "서버 수정으로 중지함: DB백업·알림 없음"})
				case !in.Active:
					line.Chips = append(line.Chips, chip{Text: "멈춤", Class: "warn", Title: "서비스가 멈춰 있음"})
				}
				if in.Binlog { // the engine's PITR log is on: binlog, oplog (a replica set), WAL archiving
					line.Chips = append(line.Chips, chip{Text: pitrLogName(in.Engine)})
				}
				// replication (docs/ha.md 5)
				if r := in.Replication; r != nil {
					if t := r.Summary(); t != "" {
						line.Chips = append(line.Chips, chip{Text: t})
					}
					if p := r.Problem(); p != "" {
						add(probRepl, chip{Text: in.Engine + " 복제 이상: " + p, Class: "bad", Title: p}, nil)
						line.Chips = append(line.Chips, chip{Text: "복제 이상: " + p, Class: "bad"})
					} else if lag, ok := r.Lagging(); ok {
						add(probRepl, chip{Text: fmt.Sprintf("%s 복제 지연 %d초", in.Engine, lag), Class: "warn"}, nil)
						line.Chips = append(line.Chips, chip{Text: fmt.Sprintf("복제 지연 %d초", lag), Class: "warn"})
					}
				}
				row.Engines = append(row.Engines, line)
			}
			// tools that came with the engines (tool_update)
			for _, t := range catalog.Tools {
				if p := packageOf(inv, t.Package); p != nil && p.Latest != "" && pkgmgr.Vercmp(p.EVR, p.Latest) < 0 {
					row.ToolUpdates = append(row.ToolUpdates, t.Package+" → "+shortEVR(p.Latest))
					add(probUpdate, chip{Text: t.Package + " " + shortEVR(p.EVR) + " → " + shortEVR(p.Latest), Class: "warn",
						Title: "저장소 최신 " + p.Latest + " · 설치됨 " + p.EVR}, &row.Installed)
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
							Title: "저장소 최신 " + p.Latest + " · 설치됨 " + p.EVR}, &row.Installed)
						update = true
					}
				}
				if e.Stopped {
					row.Installed = append(row.Installed, chip{Text: e.Name + " 중지됨", Class: "off", Title: "서버 수정으로 중지함: 수집·알림 없음"})
					continue
				}
				if e.Enabled && !e.Active {
					add(probExporter, chip{Text: e.Name + " 멈춤", Class: "bad"}, &row.Installed)
					continue
				}
				if !update {
					row.Installed = append(row.Installed, chip{Text: e.Name})
				}
			}
		}
		// backup: per engine the agent backs up; the facet is the worst engine's
		row.BackupFacet = "none"
		for _, eng := range strings.Split(row.EngineList(), ",") {
			if !api.BackupEngine(eng) {
				continue
			}
			bl := backupLine{Engine: eng, Last: lastEngineBackup[a.Hostname+"/"+eng]}
			facet := "ok"
			pol, err := s.effectivePolicy(r.Context(), a.Env, a.Hostname, eng)
			switch {
			case err == nil && !pol.Enabled:
				facet = "off"
				bl.Chips = append(bl.Chips, chip{Text: "DB백업 끔"})
			case stopped[eng]: // no backups while stopped on purpose
				facet = "off"
			default:
				b := lastOK(d.Backups, a.Hostname, eng)
				switch {
				case b == nil:
					facet = "late"
					add(probBackup, chip{Text: eng + " DB백업 없음", Class: "warn"}, nil)
					bl.Chips = append(bl.Chips, chip{Text: "DB백업 없음", Class: "warn"})
				case now.Sub(b.Manifest.StartedAt) > backupLateAfter:
					facet = "late"
					late := "DB백업 " + shortDur(now.Sub(b.Manifest.StartedAt)) + " 전"
					add(probBackup, chip{Text: eng + " " + late, Class: "warn"}, nil)
					bl.Chips = append(bl.Chips, chip{Text: late, Class: "warn"})
				}
			}
			if backupFacetRank[facet] > backupFacetRank[row.BackupFacet] {
				row.BackupFacet = facet
			}
			row.Backups = append(row.Backups, bl)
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
			add(probJob, chip{Text: j.Type + " 실패", Class: "bad"}, nil) // the job cell links it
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

func lastOK(bs []api.Backup, host, engine string) *api.Backup {
	for i := range bs {
		if bs[i].Manifest.Hostname == host && bs[i].Manifest.Engine == engine && bs[i].Status == api.BackupOK {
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

// agentRPMVersion is the version of the dba-agent rpm the inventory reports ("" when none, as on
// Windows): it differs from the running agent's when the binary was replaced without the rpm.
func agentRPMVersion(a api.Agent) string {
	if a.Inventory == nil {
		return ""
	}
	for _, p := range a.Inventory.Packages {
		if p.Name == catalog.AgentPackage {
			return shortEVR(p.EVR)
		}
	}
	return ""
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
		if len(row.Engines) == 0 {
			return []string{"none"}
		}
		return row.engineLabels()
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
		for _, l := range row.Engines {
			if strings.EqualFold(t.val, l.Engine) || strings.EqualFold(t.val, engineName(l.Engine)) {
				return true
			}
		}
		return false
	case "version":
		for _, l := range row.Engines {
			if strings.ContainsAny(t.val, "*?[") {
				if ok, _ := path.Match(t.val, l.Ver); ok {
					return true
				}
			} else if l.Ver == t.val || strings.HasPrefix(l.Ver, t.val+".") {
				return true
			}
		}
		return false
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

	// the saved view 문제 있는 서버: every problem some server has, but updates
	probCount := map[string]int{}
	for _, row := range rows {
		for k := range row.ProblemKeys {
			probCount[k]++
		}
	}
	pq := url.Values{}
	for _, k := range problemOrder {
		if k != probUpdate && probCount[k] > 0 {
			pq.Add("problem", k)
		}
	}
	v.ProblemURL = "/servers?" + pq.Encode()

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
			if len(row.Engines) == 0 {
				return "엔진 없음"
			}
			return strings.Join(row.engineLabels(), " + ")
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
			csvSafe(strings.Join(row.engineLabels(), "; ")), csvSafe(strings.Join(probs, "; ")), lb, lbs, row.LastSeen.In(kstZone).Format("2006-01-02 15:04:05")}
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
