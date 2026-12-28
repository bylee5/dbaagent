package server

import (
	"net/http"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The system status page (docs/webui.md 6.15).

type systemView struct {
	api.SystemStatus
	Error string
	Now   time.Time
}

// DiskPct is the used share of a disk, 0 when its size is unknown.
func diskPct(free, total uint64) int {
	if total == 0 {
		return 0
	}
	return int((total - free) * 100 / total)
}

// daysLeft is how many whole days are left until t.
func (v systemView) DaysLeft(t time.Time) int { return int(t.Sub(v.Now).Hours() / 24) }

func (s *Server) handleSystemPage(w http.ResponseWriter, r *http.Request) {
	v := systemView{Now: s.now()}
	if err := s.apiGet(r, "/v1/system", &v.SystemStatus); err != nil {
		v.Error = err.Error()
	}
	s.render(w, http.StatusOK, "layout", "system", s.appPage(r, "/system", v))
}
