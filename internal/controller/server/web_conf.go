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
	// FilesOff are the files turned off, FileRules the files with their own settings (5.5)
	FilesOff, FileRules int
	Where               string // where copies go: "S3 기본 버킷", "로컬 /backup/conf (10개) + S3 arch"
}

type confPolicyView struct {
	Rows     []confPolicyRow
	CanEdit  bool
	On, All  int
	Packages []string // the packages with conf files (catalog), for "off"
	Storages []string // named S3 storages, for the location
	Edit     *confFilesEdit
}

// confFilesEdit is one server's per-file policy (docs/conf-backup-redesign.md 5.5).
type confFilesEdit struct {
	Policy   api.ConfPolicy
	Rows     []confFileRow
	CanEdit  bool
	AdminOff bool // prod and the caller is not admin: cannot turn a file off
	On, All  int
}

type confFileRow struct {
	api.ConfFile
	Name   string // the path, or the engine's file name
	PkgOff bool   // the policy leaves the whole package out
	Off    bool   // the file is not copied (its rule or its package)
}

type confCard struct {
	Enabled bool
	Custom  bool
	Policy  string // "5분마다 · 400일, 파일마다 최소 10개 · 알림 기본"
	Manual  int
	Files   int // files the agent can copy, or with copies
	FilesOn int // of those, copied
	Rules   int // files with their own rule
	Where   string
	Edit    string
	Per     string // the per-file policy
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

// confWhereText says where a policy's copies go (docs/conf-backup-redesign.md 14.4).
func confWhereText(p api.ConfPolicy) string {
	s3 := "S3 기본 버킷"
	if p.Storage != "" {
		s3 = "S3 " + p.Storage
	}
	local := fmt.Sprintf("로컬 %s (%d개)", p.LocalPathOf(), p.LocalKeepOf())
	if p.LocalMaxMB > 0 {
		local = fmt.Sprintf("로컬 %s (%d개, 최대 %dMB)", p.LocalPathOf(), p.LocalKeepOf(), p.LocalMaxMB)
	}
	switch p.LocationOf() {
	case api.LocationLocal:
		return local
	case api.LocationBoth:
		return local + " + " + s3
	}
	return s3
}

func confPolicyText(p api.ConfPolicy) string {
	return fmt.Sprintf("%d분마다 · %d일, 파일마다 최소 %d개 · 직접 수정 알림 %s", p.IntervalMin, p.KeepDays, p.KeepMin, confNotifyKo(p.Notify))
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

// confPolicies is the 백업정책 page's 파일백업 tab: every server's file backup policy, or one
// server's per-file policy (?edit=<host>).
func (s *Server) confPolicies(r *http.Request, errs *[]string) *confPolicyView {
	o := opFrom(r)
	pv := &confPolicyView{Packages: catalog.ConfPackages()}
	if host := r.URL.Query().Get("edit"); host != "" {
		pv.Edit = s.confFilesEditOf(r, host, errs)
		return pv
	}
	var ps []api.ConfPolicy
	if err := s.apiGet(r, "/v1/conf-policies", &ps); err != nil {
		*errs = append(*errs, err.Error())
	}
	sel := r.URL.Query()["host"]
	for _, p := range ps {
		row := confPolicyRow{ConfPolicy: p, CanEdit: o.can(p.Env, api.RoleOperator), Sel: contains(sel, p.Hostname), Where: confWhereText(p)}
		row.AdminOff = row.CanEdit && p.Env == api.EnvProd && !o.can(p.Env, api.RoleAdmin)
		for _, fr := range p.Files {
			if fr.Off {
				row.FilesOff++
			} else {
				row.FileRules++
			}
		}
		if row.CanEdit {
			pv.CanEdit = true
		}
		if p.Enabled {
			pv.On++
		}
		pv.All++
		pv.Rows = append(pv.Rows, row)
	}
	if pv.CanEdit {
		var sts []api.Storage
		_ = s.apiGet(r, "/v1/storages", &sts)
		for _, st := range sts {
			if !st.Builtin {
				pv.Storages = append(pv.Storages, st.Name)
			}
		}
	}
	return pv
}

// confFilesEditOf is the per-file policy of host: every file the agent can copy or has copies of.
func (s *Server) confFilesEditOf(r *http.Request, host string, errs *[]string) *confFilesEdit {
	o := opFrom(r)
	var ps []api.ConfPolicy
	if err := s.apiGet(r, "/v1/conf-policies?host="+url.QueryEscape(host), &ps); err != nil || len(ps) != 1 {
		if err != nil {
			*errs = append(*errs, err.Error())
		} else {
			*errs = append(*errs, "서버 "+host+"이(가) 없습니다.")
		}
		return nil
	}
	p := ps[0]
	e := &confFilesEdit{Policy: p, CanEdit: o.can(p.Env, api.RoleOperator)}
	e.AdminOff = e.CanEdit && p.Env == api.EnvProd && !o.can(p.Env, api.RoleAdmin)
	var files []api.ConfFile
	if err := s.apiGet(r, "/v1/conf/files?host="+url.QueryEscape(host), &files); err != nil {
		*errs = append(*errs, err.Error())
	}
	for _, f := range files {
		if f.Path == "" { // an engine the agent has not reported a file of yet
			continue
		}
		row := confFileRow{ConfFile: f, Name: f.Path, PkgOff: contains(p.Off, f.Package)}
		row.Off = row.PkgOff || f.Rule.Off
		if f.Deleted && !f.Reported {
			continue // gone, and the agent no longer offers it
		}
		e.All++
		if !row.Off {
			e.On++
		}
		e.Rows = append(e.Rows, row)
	}
	return e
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
	c := &confCard{Enabled: p.Enabled, Custom: !p.Builtin, Policy: confPolicyText(p), Where: confWhereText(p),
		Edit: "/policies?tab=file&host=" + url.QueryEscape(a.Hostname), Per: "/policies?tab=file&edit=" + url.QueryEscape(a.Hostname)}
	for _, r := range p.Files {
		if !r.Off {
			c.Rules++
		}
	}
	var sets []api.ConfSet
	if err := s.apiGet(r, "/v1/conf/backups?host="+url.QueryEscape(a.Hostname), &sets); err == nil {
		c.Manual = len(sets)
	}
	var files []api.ConfFile
	if err := s.apiGet(r, "/v1/conf/files?host="+url.QueryEscape(a.Hostname), &files); err == nil {
		for _, f := range files {
			if !f.Deleted && f.Path != "" {
				c.Files++
				if !f.Rule.Off && !contains(p.Off, f.Package) {
					c.FilesOn++
				}
			}
		}
	}
	return c
}
