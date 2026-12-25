package server

import (
	"net/http"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

// The mask set page (docs/masking.md 5): the list and an editor. Anyone reads; saving and
// deleting go to PUT and DELETE /v1/mask-sets/{name}, which check the prod admin role.

type maskSetRow struct {
	api.MaskSet
	Text string // the rules, one db.table.column=method[:value] per line
}

type masksView struct {
	Sets    []maskSetRow
	Edit    *maskSetRow // the set opened (?name=), or a new one (?new=1)
	New     bool
	CanEdit bool
	Methods []string
	Engines []string
	Errors  []string
}

// maskRuleLine writes a rule as dbactl mask set --rule takes it.
func maskRuleLine(r api.MaskRule) string {
	s := r.DB + "." + r.Table + "." + r.Column + "=" + r.Method
	if r.Value != "" {
		s += ":" + r.Value
	}
	return s
}

func maskRulesText(rules []api.MaskRule) string {
	lines := make([]string, len(rules))
	for i, r := range rules {
		lines[i] = maskRuleLine(r)
	}
	return strings.Join(lines, "\n")
}

func (s *Server) handleMasksPage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	v := masksView{CanEdit: o.can(api.EnvProd, api.RoleAdmin), Methods: api.MaskMethods,
		Engines: []string{api.EngineMySQL, api.EnginePostgreSQL, api.EngineMongoDB, api.EngineMSSQL}}
	var sets []api.MaskSet
	if err := s.apiGet(r, "/v1/mask-sets", &sets); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	name := r.URL.Query().Get("name")
	for _, m := range sets {
		row := maskSetRow{MaskSet: m, Text: maskRulesText(m.Rules)}
		v.Sets = append(v.Sets, row)
		if m.Name == name {
			x := row
			v.Edit = &x
		}
	}
	if v.Edit == nil && r.URL.Query().Get("new") != "" {
		v.New, v.Edit = true, &maskSetRow{MaskSet: api.MaskSet{Engine: api.EngineMySQL}}
	}
	s.render(w, http.StatusOK, "layout", "masks", s.appPage(r, "/restore", v))
}
