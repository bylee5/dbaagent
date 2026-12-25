package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Mask sets (docs/masking.md 2): the rules that mask a prod backup restored on a stg or dev
// server. Anyone may read them; a prod admin changes them, because they decide what prod data
// leaves prod.

// handleListMaskSets: GET /v1/mask-sets.
func (s *Server) handleListMaskSets(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListMaskSets(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if list == nil {
		list = []api.MaskSet{}
	}
	writeJSON(w, http.StatusOK, list)
}

// handleGetMaskSet: GET /v1/mask-sets/{name}.
func (s *Server) handleGetMaskSet(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.GetMaskSet(r.Context(), r.PathValue("name"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handlePutMaskSet: PUT /v1/mask-sets/{name}, prod admin.
func (s *Server) handlePutMaskSet(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.can(api.EnvProd, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "prod admin role required to change mask sets")
		return
	}
	var m api.MaskSet
	if !readJSON(w, r, &m) {
		return
	}
	m.Name = r.PathValue("name")
	if err := m.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	m.UpdatedBy, m.UpdatedAt = o.User, s.now()
	if err := s.store.PutMaskSet(r.Context(), m); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "mask_set.put", m.Name, "", map[string]any{"engine": m.Engine, "rules": len(m.Rules)})
	writeJSON(w, http.StatusOK, m)
}

// handleDeleteMaskSet: DELETE /v1/mask-sets/{name}, prod admin.
func (s *Server) handleDeleteMaskSet(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.can(api.EnvProd, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "prod admin role required to change mask sets")
		return
	}
	name := r.PathValue("name")
	if err := s.store.DeleteMaskSet(r.Context(), name); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "mask_set.delete", name, "", nil)
	w.WriteHeader(http.StatusNoContent)
}

// errMask is a restore whose masking is not right (400).
var errMask = errors.New("masking")

// prepareMask fills p.Mask from p.MaskSet and refuses a prod backup restored on a stg or dev
// server without masking or an explicit no_mask (docs/masking.md 3).
func (s *Server) prepareMask(ctx context.Context, env api.Env, p *api.RestoreParams) error {
	if len(p.Mask) > 0 {
		return fmt.Errorf("%w: mask is filled from mask_set; give mask_set", errMask)
	}
	if p.MaskSet != "" && p.NoMask {
		return fmt.Errorf("%w: mask_set and no_mask together", errMask)
	}
	src := p.SourceEnv
	if src == "" {
		src = env
	}
	if p.MaskSet == "" {
		if src == api.EnvProd && env != api.EnvProd && !p.NoMask {
			return fmt.Errorf("%w: a prod backup restored on a %s server needs mask_set (dbactl mask list) or no_mask", errMask, env)
		}
		return nil
	}
	if env == api.EnvProd {
		return fmt.Errorf("%w: data restored on a prod server is not masked", errMask)
	}
	m, err := s.store.GetMaskSet(ctx, p.MaskSet)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: mask set %q does not exist", errMask, p.MaskSet)
	}
	if err != nil {
		return err
	}
	if m.Engine != p.Engine {
		return fmt.Errorf("%w: mask set %s is for %s, not %s", errMask, m.Name, m.Engine, p.Engine)
	}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errMask, err)
	}
	p.Mask = m.Rules
	return nil
}
