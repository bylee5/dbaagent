package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/bylee5/dbaagent/internal/api"
)

// Pages read through the operator API in-process, with the caller's identity, so a page
// shows exactly what the API would give the same person: one place filters by role.

type bufResponse struct {
	h    http.Header
	code int
	buf  bytes.Buffer
}

func (b *bufResponse) Header() http.Header { return b.h }
func (b *bufResponse) Write(p []byte) (int, error) {
	if b.code == 0 {
		b.code = http.StatusOK
	}
	return b.buf.Write(p)
}
func (b *bufResponse) WriteHeader(c int) {
	if b.code == 0 {
		b.code = c
	}
}

// apiError is an operator API error seen by a page.
type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Msg) }

// apiGet calls GET path on the operator API as the page's operator and decodes the result.
func (s *Server) apiGet(r *http.Request, path string, out any) error {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	rec := &bufResponse{h: http.Header{}}
	s.web.op.ServeHTTP(rec, req)
	if rec.code >= 400 {
		var e api.ErrorResponse
		_ = json.Unmarshal(rec.buf.Bytes(), &e)
		return &apiError{Status: rec.code, Msg: e.Error}
	}
	return json.Unmarshal(rec.buf.Bytes(), out)
}

// pageData loads what most pages need at once. Errors leave the field empty: a page shows
// what it could read.
type pageData struct {
	Agents  []api.Agent
	Jobs    []api.Job
	Backups []api.Backup
	Errors  []string
}

func (s *Server) load(r *http.Request, agents, jobs, backups bool) pageData {
	var d pageData
	get := func(path string, out any) {
		if err := s.apiGet(r, path, out); err != nil {
			d.Errors = append(d.Errors, path+": "+err.Error())
		}
	}
	if agents {
		get("/v1/agents", &d.Agents)
	}
	if jobs {
		get("/v1/jobs?limit=500", &d.Jobs)
	}
	if backups {
		get("/v1/backups?limit=2000", &d.Backups)
	}
	return d
}
