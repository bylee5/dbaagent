package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// The server page's maintenance, pending maintenance and backup cards
// (docs/server-maintenance.md 3, 4, 8).

type maintView struct {
	Info        api.MaintenanceInfo
	Next        string // "12월 12일(토) 03:00 ~ 06:00 (16시간 뒤)"
	EnvOrder    string // "stg · 두 번째"
	AutoLabel   string
	AutoOptions []actionOption
	CanAuto     bool
	Pending     []pendingRow
	Offered     int // rows that can be applied
	Scheduled   int
	Backups     []*backupCard
	Conf        *confCard
	Diag        *diagCard
}

type pendingRow struct {
	api.PendingItem
	KindLabel  string
	From, To   string // short versions
	StateLabel string
	StateClass string
	When       string
	Options    []versionChoice // the builds newer than the installed one
	Pickable   bool
}

type versionChoice struct {
	Value, Label       string
	Selected, Disabled bool
}

type backupCard struct {
	Engine   string
	Policy   string // "논리 · cron 0 3 * * * (Asia/Seoul) · 보존 7일·4주·12개월"
	Custom   bool   // the host's settings were saved (else the default: off)
	PITR     string // "binlog 7일"; empty when PITR is off
	Last     string
	Next     string
	Overlap  string // the maintenance window overlaps the backup time
	Disabled bool
	Edit     string // the settings form
	Manual   int    // manual backups kept
}

var envOrderKo = map[api.Env]string{api.EnvDev: "dev · 첫 번째", api.EnvStg: "stg · 두 번째", api.EnvProd: "prod · 마지막"}

// versionLabel describes a build in a version list: "8.4.13 · 최신 · 권장 · prod 3대 사용 중".
func versionLabel(o api.VersionOption) string {
	parts := []string{shortEVR(o.EVR)}
	if o.Installed {
		parts = append(parts, "설치됨")
	}
	if o.Latest {
		parts = append(parts, "최신")
	}
	if o.Recommended {
		parts = append(parts, "권장")
	}
	if u := usedLabel(o.UsedBy); u != "" {
		parts = append(parts, u)
	}
	if o.Backup != nil && !o.Backup.OK {
		parts = append(parts, "DB백업 도구 없음")
	}
	return strings.Join(parts, " · ")
}

// pitrLogName is what an engine's PITR log is called on the screens: binlog, oplog, WAL, or the
// transaction log backups of sqlserver.
func pitrLogName(engine string) string {
	switch engine {
	case api.EngineMongoDB:
		return "oplog"
	case api.EnginePostgreSQL:
		return "WAL"
	case api.EngineMSSQL:
		return "로그 백업"
	}
	return "binlog"
}

// usedLabel is "prod 3대, stg 2대 사용 중".
func usedLabel(m map[api.Env]int) string {
	var out []string
	for _, e := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
		if m[e] > 0 {
			out = append(out, fmt.Sprintf("%s %d대", e, m[e]))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, ", ") + " 사용 중"
}

var pendingKo = map[string][2]string{
	api.PendingAvailable:      {"사용 가능", "warn"},
	api.PendingScheduled:      {"예약됨", "run"},
	api.PendingRunning:        {"진행 중", "run"},
	api.PendingAuto:           {"자동 예약", "run"},
	api.PendingNotRecommended: {"최신 있음 (권장 아님)", "off"},
}

func (s *Server) maintCard(r *http.Request, a api.Agent, canOperate bool, errs *[]string) maintView {
	var v maintView
	host := url.PathEscape(a.Hostname)
	if err := s.apiGet(r, "/v1/agents/"+host+"/maintenance", &v.Info); err != nil {
		*errs = append(*errs, err.Error())
		return v
	}
	now := s.now()
	v.Next = kstRange(v.Info.NextStart, v.Info.NextEnd, now)
	if v.Info.InWindow {
		v.Next = "지금 유지관리 시간 (" + v.Info.NextEnd.In(kstZone).Format("15:04") + "까지)"
	}
	v.EnvOrder = envOrderKo[a.Env]
	envLabel := "사용 안 함"
	if v.Info.EnvAutoUpgrade {
		envLabel = "사용"
	}
	switch v.Info.AutoUpgrade {
	case api.AutoUpgradeOn:
		v.AutoLabel = "사용"
	case api.AutoUpgradeOff:
		v.AutoLabel = "사용 안 함"
	default:
		v.AutoLabel = envLabel + " (" + string(a.Env) + " 기본값)"
	}
	cur := v.Info.AutoUpgrade
	if cur == "" {
		cur = api.AutoUpgradeEnv
	}
	for _, o := range []actionOption{{Value: api.AutoUpgradeEnv, Label: string(a.Env) + " 기본값 따름 (" + envLabel + ")"},
		{Value: api.AutoUpgradeOn, Label: "사용"}, {Value: api.AutoUpgradeOff, Label: "사용 안 함"}} {
		o.Selected = o.Value == cur
		v.AutoOptions = append(v.AutoOptions, o)
	}
	v.CanAuto = canOperate

	var lists []api.VersionList
	if err := s.apiGet(r, "/v1/agents/"+host+"/versions", &lists); err != nil {
		*errs = append(*errs, err.Error())
	}
	byProg := map[string]api.VersionList{}
	for _, l := range lists {
		byProg[l.Program] = l
	}
	for _, it := range v.Info.Pending {
		row := pendingRow{PendingItem: it, KindLabel: kindLabels[it.Kind], From: shortEVR(it.Installed), To: shortEVR(it.Target)}
		k := pendingKo[it.State]
		row.StateLabel, row.StateClass = k[0], k[1]
		if it.NotBefore != nil {
			row.When = kstShort(*it.NotBefore)
		}
		switch it.State {
		case api.PendingAvailable:
			row.Pickable = canOperate
			v.Offered++
		case api.PendingScheduled, api.PendingAuto, api.PendingRunning:
			v.Scheduled++
		}
		if row.Pickable {
			for _, o := range byProg[it.Program].Versions {
				if pkgmgr.Vercmp(o.EVR, it.Installed) <= 0 {
					continue
				}
				row.Options = append(row.Options, versionChoice{Value: o.EVR, Label: versionLabel(o),
					Selected: o.EVR == it.Target, Disabled: o.Backup != nil && !o.Backup.OK})
			}
			if len(row.Options) == 0 { // the agent has not listed the repository yet
				row.Options = []versionChoice{{Value: it.Target, Label: shortEVR(it.Target), Selected: true}}
			}
		}
		v.Pending = append(v.Pending, row)
	}
	sort.SliceStable(v.Pending, func(i, j int) bool { return v.Pending[i].Pickable && !v.Pending[j].Pickable })
	v.Backups = s.backupCardsOf(r, a, v.Info, errs)
	if len(v.Backups) > 0 { // conf backup covers the engines' files for now
		v.Conf = s.confCardOf(r, a, errs)
		v.Diag = s.diagCardOf(r, a, errs)
	}
	return v
}

// backupCardsOf summarizes the backup settings of each engine on the host
// (docs/server-maintenance.md 8): a host may run MySQL and MongoDB side by side.
func (s *Server) backupCardsOf(r *http.Request, a api.Agent, mi api.MaintenanceInfo, errs *[]string) []*backupCard {
	var out []*backupCard
	if a.Inventory == nil {
		return nil
	}
	for _, in := range a.Inventory.Instances {
		if api.BackupEngine(in.Engine) { // every engine with DB backups (not only those D15 checks)
			if c := s.backupCardOf(r, a, in.Engine, mi, errs); c != nil {
				out = append(out, c)
			}
		}
	}
	return out
}

func (s *Server) backupCardOf(r *http.Request, a api.Agent, engine string, mi api.MaintenanceInfo, errs *[]string) *backupCard {
	q := "host=" + url.QueryEscape(a.Hostname) + "&engine=" + url.QueryEscape(engine)
	var p api.BackupPolicy
	if err := s.apiGet(r, "/v1/backup-policies/effective?"+q, &p); err != nil {
		*errs = append(*errs, err.Error())
		return nil
	}
	c := &backupCard{Engine: engine, Custom: p.UpdatedBy != "", Disabled: !p.Enabled,
		Edit: "/policies?edit=" + url.QueryEscape(policyKey(p))}
	ret := fmt.Sprintf("보존 %d일·%d주·%d개월", p.Retention.Daily, p.Retention.Weekly, p.Retention.Monthly)
	c.Policy = backupKo(p.Method) + " · cron " + p.Cron + " (" + p.TZ + ") · " + ret
	if p.PITR {
		c.PITR = fmt.Sprintf("%s %d일", pitrLogName(engine), p.BinlogDays)
	}
	now := s.now()
	if p.Enabled {
		if ts, err := cronNext(p.Cron, p.TZ, now, 1); err == nil && len(ts) == 1 {
			c.Next = kstShort(ts[0])
			// a backup in the next window holds the instance lock the engine upgrade needs
			if !ts[0].Before(mi.NextStart) && ts[0].Before(mi.NextEnd) || ts[0].Before(mi.NextStart) && ts[0].Add(time.Hour).After(mi.NextStart) {
				c.Overlap = "DB백업 시간(" + ts[0].In(kstZone).Format("15:04") + ")이 유지관리 시간과 겹치거나 가깝습니다. 엔진 업그레이드는 DB백업이 끝날 때까지 기다리다 시간이 모자라면 만료됩니다."
			}
		}
	}
	var manual []api.Backup
	if err := s.apiGet(r, "/v1/backups?kind="+api.BackupManual+"&status="+api.BackupOK+"&"+q, &manual); err == nil {
		c.Manual = len(manual)
	}
	var bs []api.Backup
	if err := s.apiGet(r, "/v1/backups?limit=1&status="+api.BackupOK+"&"+q, &bs); err == nil && len(bs) > 0 {
		m := bs[0].Manifest
		c.Last = kstShort(m.FinishedAt) + " (" + humanBytes(m.StoredBytes) + ")"
	}
	return c
}

// versionListsJSON gives the edit page the version lists by repository, in the shape of
// pkg_versions results, so it need not ask the agent (docs/server-maintenance.md 5).
func versionListsJSON(lists []api.VersionList) string {
	type ver struct {
		EVR    string            `json:"evr"`
		Backup *api.BackupCompat `json:"backup,omitempty"`
		Label  string            `json:"label"`
		Rec    bool              `json:"recommended,omitempty"`
	}
	type res struct {
		Repo      string `json:"repo"`
		Installed string `json:"installed,omitempty"`
		At        string `json:"at,omitempty"`
		Versions  []ver  `json:"versions"` // oldest first, like pkg_versions
	}
	out := map[string]res{}
	for _, l := range lists {
		rs := res{Repo: l.Repo, Installed: l.Installed}
		if !l.At.IsZero() {
			rs.At = kstShort(l.At)
		}
		for i := len(l.Versions) - 1; i >= 0; i-- {
			o := l.Versions[i]
			o.Installed = false // the page marks the installed build itself
			rs.Versions = append(rs.Versions, ver{EVR: o.EVR, Backup: o.Backup, Label: versionLabel(o), Rec: o.Recommended})
		}
		out[l.Repo] = rs
	}
	b, _ := json.Marshal(out)
	return string(b)
}
