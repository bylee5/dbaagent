package server

import (
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// The conf backup page's manual and policy tabs and the server page's conf backup card
// (docs/conf-backup-redesign.md 10). The automatic tab is the history view of web_config.go.

type confSetRow struct {
	api.ConfSet
	Age       string
	Old       bool // more than 90 days: a clean-up candidate
	CanDelete bool
	Files     int
}

type confHostOpt struct {
	Host string
	Env  api.Env
}

type confManualView struct {
	Sets      []confSetRow
	Hosts     []confHostOpt // servers the caller may take a conf backup of
	Host      string        // preselected
	ShowAll   bool          // deleted ones too
	CanBackup bool
}

type confPolicyRow struct {
	api.ConfPolicy
	CanEdit  bool
	AdminOff bool // prod and the caller is not admin: cannot turn it off
	Sel      bool
}

type confPolicyView struct {
	Rows     []confPolicyRow
	CanEdit  bool
	On, All  int
	Packages []string // the packages with conf files (catalog), for "off"
}

type confCard struct {
	Enabled bool
	Custom  bool
	Policy  string // "5분마다 · 400일, 파일마다 최소 10개 · 알림 기본"
	Manual  int
	Files   int // files with copies
	Edit    string
}

func confNotifyKo(n string) string {
	switch n {
	case api.ConfNotifyOff:
		return "끔"
	case api.ConfNotifyInfo:
		return "info"
	case api.ConfNotifyWarning:
		return "warning"
	}
	return "기본"
}

func confPolicyText(p api.ConfPolicy) string {
	return fmt.Sprintf("%d분마다 · %d일, 파일마다 최소 %d개 · 손 수정 알림 %s", p.IntervalMin, p.KeepDays, p.KeepMin, confNotifyKo(p.Notify))
}

// confAge is how old t is, in words.
func confAge(t, now time.Time) (string, bool) {
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d분", int(d.Minutes())), false
	case d < 48*time.Hour:
		return fmt.Sprintf("%d시간", int(d.Hours())), false
	}
	days := int(d.Hours() / 24)
	return fmt.Sprintf("%d일", days), days > 90
}

func (s *Server) confManualTab(r *http.Request, v *configView) {
	o := opFrom(r)
	q := r.URL.Query()
	m := &confManualView{Host: q.Get("host"), ShowAll: q.Get("deleted") == "1"}
	var agents []api.Agent
	if err := s.apiGet(r, "/v1/agents", &agents); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	for _, a := range agents {
		if o.can(a.Env, api.RoleOperator) {
			m.Hosts = append(m.Hosts, confHostOpt{Host: a.Hostname, Env: a.Env})
			m.CanBackup = true
		}
	}
	path := "/v1/conf/backups?limit=500"
	if m.ShowAll {
		path += "&deleted=1"
	}
	if m.Host != "" {
		path += "&host=" + url.QueryEscape(m.Host)
	}
	var sets []api.ConfSet
	if err := s.apiGet(r, path, &sets); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	now := s.now()
	for _, cs := range sets {
		row := confSetRow{ConfSet: cs, CanDelete: cs.DeletedAt == nil && o.can(cs.Env, confDeleteRole(cs.Env))}
		row.Age, row.Old = confAge(cs.CreatedAt, now)
		for _, c := range cs.Copies {
			if c.DeletedAt == nil {
				row.Files++
			}
		}
		m.Sets = append(m.Sets, row)
	}
	v.Manual = m
}

func (s *Server) confPolicyTab(r *http.Request, v *configView) {
	o := opFrom(r)
	pv := &confPolicyView{Packages: catalog.ConfPackages()}
	var ps []api.ConfPolicy
	if err := s.apiGet(r, "/v1/conf-policies", &ps); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	sel := r.URL.Query()["host"]
	for _, p := range ps {
		row := confPolicyRow{ConfPolicy: p, CanEdit: o.can(p.Env, api.RoleOperator), Sel: contains(sel, p.Hostname)}
		row.AdminOff = row.CanEdit && p.Env == api.EnvProd && !o.can(p.Env, api.RoleAdmin)
		if row.CanEdit {
			pv.CanEdit = true
		}
		if p.Enabled {
			pv.On++
		}
		pv.All++
		pv.Rows = append(pv.Rows, row)
	}
	v.Policies = pv
}

// confCardOf summarizes a server's conf backup for its page.
func (s *Server) confCardOf(r *http.Request, a api.Agent, errs *[]string) *confCard {
	var ps []api.ConfPolicy
	if err := s.apiGet(r, "/v1/conf-policies?host="+url.QueryEscape(a.Hostname), &ps); err != nil || len(ps) != 1 {
		if err != nil {
			*errs = append(*errs, err.Error())
		}
		return nil
	}
	p := ps[0]
	c := &confCard{Enabled: p.Enabled, Custom: !p.Builtin, Policy: confPolicyText(p),
		Edit: "/config?tab=policy&host=" + url.QueryEscape(a.Hostname)}
	var sets []api.ConfSet
	if err := s.apiGet(r, "/v1/conf/backups?host="+url.QueryEscape(a.Hostname), &sets); err == nil {
		c.Manual = len(sets)
	}
	var files []api.ConfFile
	if err := s.apiGet(r, "/v1/conf/files?host="+url.QueryEscape(a.Hostname), &files); err == nil {
		for _, f := range files {
			if !f.Deleted {
				c.Files++
			}
		}
	}
	return c
}
