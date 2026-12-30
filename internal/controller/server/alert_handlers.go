package server

import (
	"net/http"
	"strconv"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// alertStatuses are the statuses a filter may name.
var alertStatuses = map[string]bool{notify.StatusQueued: true, notify.StatusSent: true, notify.StatusFailed: true,
	notify.StatusDropped: true, notify.StatusNoChannel: true, notify.StatusOff: true, notify.StatusMuted: true, notify.StatusGrouped: true}

// handleListAlerts serves the alert log (DESIGN 9.6): GET /v1/alerts?env=&severity=&status=&q=
// &since=&until=&before=&limit=. Rows of an env need the viewer role there; rows without an env
// are shown to anyone with a role.
func (s *Server) handleListAlerts(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.AlertFilter{Severity: q.Get("severity"), Status: q.Get("status"), Text: q.Get("q")}
	switch env := q.Get("env"); env {
	case "":
	case "global":
		f.Global = true
	default:
		if f.Env = api.Env(env); !f.Env.Valid() {
			writeErr(w, http.StatusBadRequest, "env must be prod, stg, dev or global")
			return
		}
	}
	switch f.Severity {
	case "", string(notify.Info), string(notify.Warning), string(notify.Critical):
	default:
		writeErr(w, http.StatusBadRequest, "severity must be info, warning or critical")
		return
	}
	if f.Status != "" && !alertStatuses[f.Status] {
		writeErr(w, http.StatusBadRequest, "status must be queued, sent, failed, dropped, no_channel, off, muted or grouped")
		return
	}
	if len(f.Text) > 200 {
		writeErr(w, http.StatusBadRequest, "q: at most 200 characters")
		return
	}
	var err error
	if f.Since, err = optTime(q.Get("since")); err == nil {
		f.Until, err = optTime(q.Get("until"))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if v := q.Get("before"); v != "" {
		if f.BeforeID, err = strconv.ParseInt(v, 10, 64); err != nil {
			writeErr(w, http.StatusBadRequest, "before must be an alert id")
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		f.Limit, _ = strconv.Atoi(v)
	}
	want := auditPage(f.Limit)
	out := []api.AlertRecord{}
	// rows the caller may not see are skipped; read further pages until the page is full
	for len(out) < want {
		page, err := s.store.ListAlerts(r.Context(), f)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		for _, a := range page {
			if a.Env != "" && !o.can(a.Env, api.RoleViewer) {
				continue
			}
			out = append(out, a)
			if len(out) == want {
				break
			}
		}
		if len(page) < auditPage(f.Limit) {
			break
		}
		f.BeforeID = page[len(page)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}
