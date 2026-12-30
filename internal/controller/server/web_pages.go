package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

// navItem is a header menu entry.
type navItem struct {
	Href, Label string
	Active      bool
}

// navGroup is a top menu entry: its pages show as the second row (docs/webui.md 4.1).
type navGroup struct {
	Label string
	Items []navItem
}

// webMenu groups the pages by task. A page names the item it belongs to (appPage's active):
// detail and review pages name their list.
var webMenu = []navGroup{
	{Label: "확인할 것", Items: []navItem{{Href: "/", Label: "확인할 것"}}},
	{Label: "서버", Items: []navItem{{Href: "/servers", Label: "서버"}}},
	{Label: "변경", Items: []navItem{{Href: "/packages", Label: "패키지"}, {Href: "/changes", Label: "배포"}, {Href: "/jobs", Label: "실행이력"}}},
	{Label: "백업", Items: []navItem{{Href: "/backups", Label: "DB백업"}, {Href: "/restore", Label: "DB복구"}, {Href: "/config", Label: "파일백업"},
		{Href: "/policies", Label: "백업정책"}, {Href: "/storage", Label: "스토리지"}}},
	{Label: "모니터링", Items: []navItem{{Href: "/alerts", Label: "얼럿로그"}, {Href: "/logs", Label: "로그수집"}, {Href: "/diag", Label: "서버진단"}}},
	{Label: "관리", Items: []navItem{{Href: "/system", Label: "시스템"}, {Href: "/audit", Label: "감사로그"}, {Href: "/masks", Label: "마스킹"}, {Href: "/alerts/rules", Label: "얼럿설정"}}},
}

// menu is the top row (a group's link is its first page) and the active group's pages.
func menu(active string) (top, sub []navItem) {
	for _, g := range webMenu {
		on := false
		items := make([]navItem, len(g.Items))
		for i, it := range g.Items {
			it.Active = it.Href == active
			on = on || it.Active
			items[i] = it
		}
		top = append(top, navItem{Href: g.Items[0].Href, Label: g.Label, Active: on})
		if on && len(items) > 1 {
			sub = items
		}
	}
	return top, sub
}

// serverHub is the bar of one server's pages (docs/webui.md 6.8.1): the server pages, and the
// list pages filtered to exactly that server, link each other with the same tabs.
type serverHub struct {
	Host string
	Env  api.Env
	Tabs []navItem
}

// hubTabs are the hub's pages: the tab key, its label and its URL for a host.
var hubTabs = []struct {
	key, label string
	url        func(host string) string
}{
	{"overview", "개요", func(h string) string { return "/servers/" + url.PathEscape(h) }},
	{"edit", "수정", func(h string) string { return "/servers/" + url.PathEscape(h) + "/edit" }},
	{"backups", "DB백업", func(h string) string { return "/backups?" + url.Values{"host": {h}}.Encode() }},
	{"config", "파일백업", func(h string) string { return "/config?" + url.Values{"host": {h}}.Encode() }},
	{"jobs", "실행이력", func(h string) string { return "/jobs?" + url.Values{"host": {h}}.Encode() }},
	{"logs", "로그", func(h string) string { return "/logs/search?" + url.Values{"host": {h}}.Encode() }},
	{"diag", "진단", func(h string) string { return "/diag?" + url.Values{"host": {h}}.Encode() }},
	{"alerts", "얼럿", func(h string) string { return "/alerts?" + url.Values{"q": {h}}.Encode() }},
	{"audit", "감사", func(h string) string { return "/audit?" + url.Values{"target": {h}}.Encode() }},
}

// hubOf finds the server a page is about and its tab: the path for the server pages, the one
// host filter for the lists. "" when the page is not about one server.
func hubOf(r *http.Request) (host, tab string) {
	q, p := r.URL.Query(), r.URL.Path
	one := func(k string) string {
		if v := q[k]; len(v) == 1 && !strings.ContainsAny(v[0], "*? ") {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	switch {
	case strings.HasPrefix(p, "/servers/"):
		rest := strings.TrimPrefix(p, "/servers/")
		if h, sub, ok := strings.Cut(rest, "/"); ok {
			if sub == "edit" || sub == "review" {
				return h, "edit"
			}
			return "", ""
		}
		return rest, "overview"
	case p == "/backups":
		return one("host"), "backups"
	case p == "/config":
		return one("host"), "config"
	case p == "/jobs" || strings.HasPrefix(p, "/jobs/"):
		return one("host"), "jobs"
	case p == "/logs/search":
		return one("host"), "logs"
	case p == "/diag":
		return one("host"), "diag"
	case p == "/alerts":
		return one("q"), "alerts"
	case p == "/audit":
		return one("target"), "audit"
	}
	return "", ""
}

// hub is the page's server hub, nil when it is not about one server the user can see.
func (s *Server) hub(r *http.Request) *serverHub {
	host, tab := hubOf(r)
	if host == "" {
		return nil
	}
	a, err := s.store.GetAgentByHostname(r.Context(), host)
	if err != nil {
		return nil
	}
	o := opFrom(r)
	if !o.can(a.Env, api.RoleViewer) {
		return nil
	}
	h := &serverHub{Host: a.Hostname, Env: a.Env}
	for _, t := range hubTabs {
		if t.key == "edit" && !o.can(a.Env, api.RoleOperator) && tab != "edit" {
			continue
		}
		h.Tabs = append(h.Tabs, navItem{Href: t.url(a.Hostname), Label: t.label, Active: t.key == tab})
	}
	return h
}

// appPage is the data every app page gets; Data holds the page's own.
type appPage struct {
	Asset, CSRF, User, RoleSummary string
	Nav, SubNav                    []navItem // menu(active)
	Hub                            *serverHub
	Running                        int
	SysProblems                    int // failed system checks (system.go), a minute old at most
	Roles                          []api.UserRole
	Data                           any
}

func (s *Server) appPage(r *http.Request, active string, data any) appPage {
	o := opFrom(r)
	top, sub := menu(active)
	p := appPage{Asset: s.web.asset, CSRF: webSessFrom(r).CSRF, User: o.User, RoleSummary: roleSummary(o.Roles),
		Nav: top, SubNav: sub, Hub: s.hub(r), Roles: o.Roles, Data: data}
	var jobs []api.Job
	if err := s.apiGet(r, "/v1/jobs?limit=200", &jobs); err == nil {
		for _, j := range jobs {
			if !j.State.Terminal() && j.State != api.JobPending {
				p.Running++
			}
		}
	}
	p.SysProblems = s.systemProblemCount()
	return p
}

// webPages registers the app pages; all need a full session.
func (s *Server) webPages(mux *http.ServeMux) {
	page := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.requireWeb(false, h)) }
	page("GET /{$}", s.handleHomePage)
	page("GET /servers", s.handleServersPage)
	page("GET /servers.csv", s.handleServersCSV)
	page("GET /servers/{host}", s.handleServerPage)
	page("GET /servers/{host}/edit", s.handleServerEditPage)
	page("GET /servers/{host}/review", s.handleServerReviewPage)
	page("GET /changes/{id}", s.handleChangePage)
	page("GET /packages", s.handlePackagesPage)
	page("GET /packages/{name}", s.handlePackagePage)
	page("GET /packages/{name}/review", s.handlePackageReviewPage)
	page("GET /changes", s.handleChangesPage)
	page("GET /rollouts/{id}", s.handleRolloutPage)
	page("GET /jobs", s.handleJobsPage)
	page("GET /jobs/new", s.handleNewJobRedirect)
	page("GET /backups/new", s.handleNewBackupPage)
	page("GET /config/apply", s.handleConfigApplyPage)
	page("GET /masks", s.handleMasksPage)
	page("GET /alerts/rules", s.handleAlertRulesPage)
	page("GET /jobs/{id}", s.handleJobPage)
	page("GET /backups", s.handleBackupsPage)
	page("GET /restore", s.handleRestorePage)
	page("GET /storage", s.handleStoragePage)
	page("GET /config", s.handleConfigPage)
	page("GET /policies", s.handlePoliciesPage)
	page("GET /policies/cron", s.handleCronPreview)
	page("GET /diag", s.handleDiagPage)
	page("GET /diag/policy", s.handleDiagPolicyPage)
	page("GET /diag/{id}", s.handleDiagCapturePage)
	page("GET /alerts", s.handleAlertsPage)
	page("GET /logs", s.handleLogsPage)
	page("GET /logs/policy", s.handleLogsPolicyPage)
	page("GET /logs/sources/new", s.handleLogSourcePage)
	page("GET /logs/sources/{name}", s.handleLogSourcePage)
	page("GET /logs/search", s.handleLogsSearchPage)
	page("GET /logs/storage", s.handleLogsStoragePage)
	page("GET /audit", s.handleAuditPage)
	page("GET /system", s.handleSystemPage)
	page("GET /audit.csv", s.handleAuditCSV)
}
