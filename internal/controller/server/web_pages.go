package server

import (
	"net/http"

	"github.com/bylee5/dbaagent/internal/api"
)

// navItem is a header menu entry.
type navItem struct {
	Href, Label string
	Active      bool
}

var webNav = []navItem{
	{Href: "/servers", Label: "서버"},
	{Href: "/jobs", Label: "Job"},
	{Href: "/backups", Label: "백업"},
	{Href: "/config", Label: "설정 이력"},
	{Href: "/policies", Label: "정책·일정"},
	{Href: "/audit", Label: "감사 로그"},
}

// appPage is the data every app page gets; Data holds the page's own.
type appPage struct {
	Asset, CSRF, User, RoleSummary string
	Nav                            []navItem
	Running                        int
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
	return appPage{Asset: s.web.asset, CSRF: webSessFrom(r).CSRF, User: o.User, RoleSummary: roleSummary(o.Roles),
		Nav: nav, Roles: o.Roles, Data: data}
}

// webPages registers the app pages; all need a full session.
func (s *Server) webPages(mux *http.ServeMux) {
	page := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.requireWeb(false, h)) }
	page("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, http.StatusOK, "layout", "home", s.appPage(r, "", nil))
	})
}
