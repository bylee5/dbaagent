package server

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Backup tool compatibility (DESIGN 6.3, D15). Agents read the rules before installing or
// updating a server package; only an admin in every env may change them, since they decide
// what may be installed in prod.

var (
	seriesRe  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
	versionRe = regexp.MustCompile(`^[0-9A-Za-z.+~^_]+$`)
	repoIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

func (s *Server) handleAgentCompat(w http.ResponseWriter, r *http.Request) {
	rules, err := s.store.ListCompat(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(rules))
}

func (s *Server) handleListCompat(w http.ResponseWriter, r *http.Request) {
	s.handleAgentCompat(w, r) // every operator may read them
}

func nonNil(r []api.CompatRule) []api.CompatRule {
	if r == nil {
		return []api.CompatRule{}
	}
	return r
}

func validCompat(c api.CompatRule) error {
	switch {
	case !catalog.BackedUp[c.ServerPackage]:
		var pk []string
		for p := range catalog.BackedUp {
			pk = append(pk, p)
		}
		sort.Strings(pk)
		return fmt.Errorf("server_package must be one of %s", strings.Join(pk, ", "))
	case c.Series != api.CompatAny && !seriesRe.MatchString(c.Series):
		return fmt.Errorf("series must be %q or a version prefix like 8.4", api.CompatAny)
	case !repoIDRe.MatchString(c.ToolRepo):
		return fmt.Errorf("invalid tool_repo %q", c.ToolRepo)
	case !repoIDRe.MatchString(c.ToolPackage):
		return fmt.Errorf("invalid tool_package %q", c.ToolPackage)
	case c.MinToolVersion != "" && !versionRe.MatchString(c.MinToolVersion):
		return fmt.Errorf("invalid min_tool_version %q", c.MinToolVersion)
	case len(c.Note) > 255:
		return fmt.Errorf("note is longer than 255 characters")
	}
	return nil
}

func (s *Server) handlePutCompat(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	var c api.CompatRule
	if !readJSON(w, r, &c) {
		return
	}
	if err := validCompat(c); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c.UpdatedBy, c.UpdatedAt = o.User, s.now()
	if err := s.store.PutCompat(r.Context(), c); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "compat.put", c.ServerPackage+" "+c.Series, "", c)
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleDeleteCompat(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	pkg, series := r.PathValue("pkg"), r.PathValue("series")
	if err := s.store.DeleteCompat(r.Context(), pkg, series); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "compat.delete", pkg+" "+series, "", nil)
	w.WriteHeader(http.StatusNoContent)
}
