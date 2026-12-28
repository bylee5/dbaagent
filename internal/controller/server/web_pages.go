package server

import (
	"net/http"

	"github.com/bylee5/dbaagent/internal/api"
)

// navItem is a header menu entry.
type navItem struct {
	Href, Label string
	Active      bool
	Right       bool // shown at the right end of the top bar, apart from the main menu
}

var webNav = []navItem{
	{Href: "/servers", Label: "서버"},
	{Href: "/packages", Label: "패키지"},
	{Href: "/backups", Label: "DB백업"},
	{Href: "/restore", Label: "DB복구"},
	{Href: "/storage", Label: "스토리지"},
	{Href: "/config", Label: "파일백업"},
	{Href: "/policies", Label: "백업정책"},
	{Href: "/diag", Label: "서버진단"},
	{Href: "/logs", Label: "로그수집"},
	{Href: "/alerts", Label: "얼럿로그"},
	{Href: "/system", Label: "시스템", Right: true},
	{Href: "/audit", Label: "감사로그", Right: true},
}

// appPage is the data every app page gets; Data holds the page's own.
type appPage struct {
	Asset, CSRF, User, RoleSummary string
	Nav                            []navItem
	Running                        int
	SysProblems                    int // failed system checks (system.go), a minute old at most
	Roles                          []api.UserRole
	Data                           any
}

func (s *Server) appPage(r *http.Request, active string, data any) appPage {
	o := opFrom(r)
	nav := make([]navItem, len(webNav))
	copy(nav, webNav)
	for i := range nav {
		nav[i].Active = nav[i].Href == active
	}
	p := appPage{Asset: s.web.asset, CSRF: webSessFrom(r).CSRF, User: o.User, RoleSummary: roleSummary(o.Roles),
		Nav: nav, Roles: o.Roles, Data: data}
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
	page("GET /{$}", func(w http.ResponseWriter, r *http.Request) { redirect(w, r, "/servers") })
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
	page("GET /logs/search", s.handleLogsSearchPage)
	page("GET /logs/storage", s.handleLogsStoragePage)
	page("GET /audit", s.handleAuditPage)
	page("GET /system", s.handleSystemPage)
	page("GET /audit.csv", s.handleAuditCSV)
}
