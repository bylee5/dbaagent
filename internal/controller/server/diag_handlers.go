package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

// Diagnostic capture (docs/diag.md 7): agents report captures with their bundle; the
// controller keeps them in the metadata database and serves them, parsed, to people.

func validDiagEngine(e string) bool { return e == api.EngineMySQL || e == api.EngineMongoDB }

// effectiveDiagPolicy is the stored policy, else the default (off).
func (s *Server) effectiveDiagPolicy(ctx context.Context, env api.Env, host, engine string) (api.DiagPolicy, error) {
	p, err := s.store.GetDiagPolicy(ctx, env, host, engine)
	if errors.Is(err, store.ErrNotFound) {
		return api.DefaultDiagPolicy(env, host, engine), nil
	}
	return p, err
}

// handleAgentDiagPolicy: GET /v1/agents/{id}/diag-policy?engine=
func (s *Server) handleAgentDiagPolicy(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	eng := r.URL.Query().Get("engine")
	if !validDiagEngine(eng) {
		writeErr(w, http.StatusBadRequest, "engine: mysql or mongodb")
		return
	}
	p, err := s.effectiveDiagPolicy(r.Context(), a.Env, a.Hostname, eng)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// diagBodyMax is the largest capture report: a 16MiB bundle is about 21.4MiB in base64, and
// the record around it is small.
const diagBodyMax = api.DiagMaxBundle*4/3 + 2<<20

// handleAgentDiagCapture: POST /v1/agents/{id}/diag-captures
func (s *Server) handleAgentDiagCapture(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var d api.DiagCapture
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, diagBodyMax))
	if err := dec.Decode(&d); err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("capture report over %d bytes", diagBodyMax))
			return
		}
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if len(d.Data) > api.DiagMaxBundle {
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("bundle of %d bytes is over %d", len(d.Data), api.DiagMaxBundle))
		return
	}
	if err := checkDiagReport(d); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	if old, err := s.store.GetDiagCapture(ctx, d.ID); err == nil {
		if old.AgentID != a.ID {
			writeErr(w, http.StatusConflict, "capture "+d.ID+" was reported by another agent")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": d.ID}) // sent again: the outbox retried
		return
	}
	data := s.acceptDiag(&d, a)
	if err := s.store.CreateDiagCapture(ctx, d, data); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeJSON(w, http.StatusOK, map[string]string{"id": d.ID})
			return
		}
		s.storeErr(w, err)
		return
	}
	s.log.Info("diag capture", "id", d.ID, "host", a.Hostname, "engine", d.Engine, "trigger", d.Trigger, "status", d.Status, "bytes", d.Size)
	if d.Status == api.DiagOK {
		s.diagEnforceTotal(ctx)
		s.diagNotify(ctx, a, d)
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": d.ID})
}

// checkDiagReport refuses reports no agent sends; a bundle that does not check out is
// recorded as failed instead (acceptDiag).
func checkDiagReport(d api.DiagCapture) error {
	switch {
	case !api.DiagCaptureIDRe.MatchString(d.ID):
		return fmt.Errorf("id %q", d.ID)
	case !validDiagEngine(d.Engine):
		return fmt.Errorf("engine %q", d.Engine)
	case d.Trigger != api.DiagManualTrigger && !diagTriggerNameRe.MatchString(d.Trigger):
		return fmt.Errorf("trigger %q", d.Trigger)
	case d.Status != api.DiagOK && d.Status != api.DiagFailed:
		return fmt.Errorf("status %q: ok or failed", d.Status)
	case d.StartedAt.IsZero() || d.FinishedAt.Before(d.StartedAt):
		return errors.New("started_at and finished_at")
	case len(d.Values) > 20 || len(d.Files) > parse.DefaultLimits.MaxFiles+1 || len(d.Dropped) > parse.DefaultLimits.MaxFiles:
		return errors.New("too many values or files")
	case len(d.JobID) > 64 || d.Stopped != "" && d.Stopped != "disk" && d.Stopped != "size":
		return errors.New("job_id or stopped")
	}
	return nil
}

// acceptDiag fills in what the controller records and checks the bundle; it returns the bundle
// to store, nil for a failed capture.
func (s *Server) acceptDiag(d *api.DiagCapture, a api.Agent) []byte {
	data := d.Data
	d.Data = nil
	d.AgentID, d.Hostname, d.Env, d.RecordedAt, d.DeletedAt = a.ID, a.Hostname, a.Env, s.now(), nil
	d.Note = truncRunes(strings.TrimSpace(d.Note), 500)
	d.Message = truncRunes(d.Message, 1000)
	if len(d.Errors) > 50 {
		d.Errors = d.Errors[:50]
	}
	for i, e := range d.Errors {
		d.Errors[i] = truncRunes(e, 500)
	}
	if d.Status != api.DiagOK {
		d.Size, d.SHA256, d.Files = 0, "", nil
		return nil
	}
	if err := checkBundle(*d, data); err != nil {
		d.Status, d.Message = api.DiagFailed, "묶음 확인 실패: "+err.Error()
		d.Size, d.SHA256, d.Files = 0, "", nil
		return nil
	}
	d.Size = int64(len(data))
	return data
}

// checkBundle reads the bundle with the cache's rules: the files must be the reported ones.
func checkBundle(d api.DiagCapture, data []byte) error {
	if len(data) == 0 {
		return errors.New("no bundle")
	}
	if got := sha256Hex(data); got != d.SHA256 {
		return fmt.Errorf("sha256 %s, reported %s", got, d.SHA256)
	}
	want := map[string]int64{}
	for _, f := range d.Files {
		want[f.Name] = f.Size
	}
	seen := 0
	err := parse.ReadBundle(bytesReader(data), parse.DefaultLimits, func(name string, size int64, r io.Reader) error {
		if sz, ok := want[name]; !ok || sz != size {
			return fmt.Errorf("%s is not in the reported files", name)
		}
		seen++
		_, err := io.Copy(io.Discard, r)
		return err
	})
	if err == nil && seen != len(want) {
		err = fmt.Errorf("%d of %d reported files in the bundle", seen, len(want))
	}
	return err
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// ---------- operator API ----------

// canDiagDetail: the files of a prod capture can hold query text (docs/diag.md 8).
func canDiagDetail(o operator, env api.Env) bool {
	if env == api.EnvProd {
		return o.can(env, api.RoleOperator)
	}
	return o.can(env, api.RoleViewer)
}

// diagCapture reads a capture the caller may see; detail also needs canDiagDetail and is
// audited for prod (once a day per person and capture).
func (s *Server) diagCapture(w http.ResponseWriter, r *http.Request, detail bool) (api.DiagCapture, bool) {
	o := opFrom(r)
	d, err := s.store.GetDiagCapture(r.Context(), r.PathValue("id"))
	if err != nil || !o.can(d.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no capture "+r.PathValue("id"))
		return d, false
	}
	if detail {
		if !canDiagDetail(o, d.Env) {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s to read a capture's files (they hold query text)", d.Env))
			return d, false
		}
		if d.Env == api.EnvProd {
			key := o.User + "|" + d.ID + "|" + s.now().UTC().Format("2006-01-02")
			if _, seen := s.diag.viewed.LoadOrStore(key, true); !seen {
				s.audit(r.Context(), o.User, "diag.view", d.ID, d.Env, map[string]any{"host": d.Hostname, "engine": d.Engine, "path": r.URL.Path})
			}
		}
	}
	return d, true
}

func parseTimeParam(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", v)
}

// handleListDiagCaptures: GET /v1/diag/captures?env=&host=&engine=&trigger=&status=&from=&to=&limit=
func (s *Server) handleListDiagCaptures(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.DiagFilter{Env: api.Env(q.Get("env")), Hostname: q.Get("host"), Engine: q.Get("engine"), Trigger: q.Get("trigger"), Status: q.Get("status")}
	var err error
	if f.Since, err = parseTimeParam(q.Get("from")); err == nil {
		f.Until, err = parseTimeParam(q.Get("to"))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "from, to: RFC3339 or YYYY-MM-DD")
		return
	}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 200
	}
	list, err := s.store.ListDiagCaptures(r.Context(), f)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.DiagCapture{}
	for _, d := range list {
		if o.can(d.Env, api.RoleViewer) {
			out = append(out, d)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetDiagCapture: GET /v1/diag/captures/{id}
func (s *Server) handleGetDiagCapture(w http.ResponseWriter, r *http.Request) {
	if d, ok := s.diagCapture(w, r, false); ok {
		writeJSON(w, http.StatusOK, d)
	}
}

// diagFile opens a file of the capture's cache after checking its name.
func (s *Server) diagFile(w http.ResponseWriter, r *http.Request, d api.DiagCapture, name string) (*os.File, bool) {
	if !diagHasFile(d, name) {
		writeErr(w, http.StatusNotFound, "no file "+name+" in capture "+d.ID)
		return nil, false
	}
	dir, err := s.diagCache(r.Context(), d)
	if err != nil {
		s.diagCacheErr(w, err)
		return nil, false
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		writeErr(w, http.StatusNotFound, "no file "+name+" in capture "+d.ID)
		return nil, false
	}
	return f, true
}

func diagHasFile(d api.DiagCapture, name string) bool {
	if !parse.ValidName(name) {
		return false
	}
	for _, f := range d.Files {
		if f.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) diagCacheErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusGone, "the capture's bundle was deleted")
	default:
		s.log.Error("diag cache", "err", err)
		writeErr(w, http.StatusInternalServerError, "reading the bundle failed: "+err.Error())
	}
}

// handleDiagFile: GET /v1/diag/captures/{id}/files/{name}[?page=N] is the file, or its N-th
// TS page (1 is the first; X-Pages says how many there are).
func (s *Server) handleDiagFile(w http.ResponseWriter, r *http.Request) {
	d, ok := s.diagCapture(w, r, true)
	if !ok {
		return
	}
	f, ok := s.diagFile(w, r, d, r.PathValue("name"))
	if !ok {
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	pg := r.URL.Query().Get("page")
	if pg == "" {
		fi, _ := f.Stat()
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
		_, _ = io.Copy(w, f)
		return
	}
	n, err := strconv.Atoi(pg)
	if err != nil || n < 1 {
		writeErr(w, http.StatusBadRequest, "page: 1 or more")
		return
	}
	pages, err := parse.SplitPages(f)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if n > len(pages) {
		writeErr(w, http.StatusNotFound, fmt.Sprintf("page %d of %d", n, len(pages)))
		return
	}
	w.Header().Set("X-Pages", strconv.Itoa(len(pages)))
	p := pages[n-1]
	if !p.TS.IsZero() {
		_, _ = io.WriteString(w, "TS "+p.TS.UTC().Format(time.RFC3339Nano)+"\n")
	}
	_, _ = io.WriteString(w, strings.Join(p.Lines, "\n")+"\n")
}

// handleDiagDownload: GET /v1/diag/captures/{id}/download is the bundle as it was sent.
func (s *Server) handleDiagDownload(w http.ResponseWriter, r *http.Request) {
	d, ok := s.diagCapture(w, r, true)
	if !ok {
		return
	}
	data, err := s.store.GetDiagBlob(r.Context(), d.ID)
	if err != nil {
		s.diagCacheErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s-%s.tar.gz"`, d.Hostname, d.Engine, d.ID))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

const diagSearchLimit = 2000

// handleDiagSearch: GET /v1/diag/captures/{id}/search?q=&file=&context=
func (s *Server) handleDiagSearch(w http.ResponseWriter, r *http.Request) {
	d, ok := s.diagCapture(w, r, true)
	if !ok {
		return
	}
	q := r.URL.Query()
	pat := q.Get("q")
	if pat == "" || len(pat) > 200 {
		writeErr(w, http.StatusBadRequest, "q: 1..200 characters")
		return
	}
	ctxLines, _ := strconv.Atoi(q.Get("context"))
	if ctxLines < 0 || ctxLines > parse.MaxGrepContext {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("context: 0..%d", parse.MaxGrepContext))
		return
	}
	var names []string
	if f := q.Get("file"); f != "" {
		if !diagHasFile(d, f) {
			writeErr(w, http.StatusNotFound, "no file "+f+" in capture "+d.ID)
			return
		}
		names = []string{f}
	} else {
		for _, f := range d.Files {
			names = append(names, f.Name)
		}
	}
	dir, err := s.diagCache(r.Context(), d)
	if err != nil {
		s.diagCacheErr(w, err)
		return
	}
	out := []api.DiagSearchFile{}
	left := diagSearchLimit
	for _, n := range names {
		if left <= 0 {
			break
		}
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			continue
		}
		lines, full, err := parse.Grep(f, pat, ctxLines, left)
		f.Close()
		if err != nil || len(lines) == 0 {
			continue
		}
		left -= len(lines)
		sf := api.DiagSearchFile{File: n, Full: full}
		for _, l := range lines {
			sf.Lines = append(sf.Lines, api.DiagGrepLine{Line: l.Line, Text: l.Text, Match: l.Match})
		}
		out = append(out, sf)
	}
	writeJSON(w, http.StatusOK, out)
}

// diagKind finds the capture's file of kind ("" if none).
func diagKind(d api.DiagCapture, kind string) string {
	for _, f := range d.Files {
		if _, k, ok := parse.SplitName(f.Name); ok && k == kind {
			return f.Name
		}
	}
	return ""
}

// DiagPage is one TS page of rows.
type DiagPage struct {
	TS   time.Time   `json:"ts"`
	Rows []parse.Row `json:"rows"`
}

// DiagSeries is a status or serverStatus time series with the presets that apply. A sample
// without the value is null.
type DiagSeries struct {
	Times   []time.Time           `json:"times"`
	Names   []string              `json:"names"`
	Values  map[string][]*float64 `json:"values"`
	Presets []DiagPreset          `json:"presets"`
	Counter map[string]bool       `json:"counter"` // series shown as a rate (per second)
}

// DiagPreset is a preset resolved against the capture's variables.
type DiagPreset struct {
	Name    string   `json:"name"`
	Vars    []string `json:"vars"`
	Missing []string `json:"missing,omitempty"` // entries no variable of the capture answers
}

// diagViews are the parsed views: the files they read.
var diagViews = map[string][]string{
	"status":       {"mysqladmin"},
	"processlist":  {"processlist"},
	"innodb-trx":   {"innodb-trx"},
	"lock-waits":   {"lock-waits"},
	"mutex":        {"mutex-status1", "mutex-status2"},
	"lsof":         {"lsof"},
	"serverstatus": {"serverstatus"},
	"currentop":    {"currentop"},
}

// handleDiagView: GET /v1/diag/captures/{id}/view/{kind} is a file parsed for the screens.
func (s *Server) handleDiagView(w http.ResponseWriter, r *http.Request) {
	d, ok := s.diagCapture(w, r, true)
	if !ok {
		return
	}
	kind := r.PathValue("kind")
	need, known := diagViews[kind]
	if !known {
		names := make([]string, 0, len(diagViews))
		for k := range diagViews {
			names = append(names, k)
		}
		sort.Strings(names)
		writeErr(w, http.StatusBadRequest, "kind: one of "+strings.Join(names, ", "))
		return
	}
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	for _, k := range need {
		name := diagKind(d, k)
		if name == "" {
			writeErr(w, http.StatusNotFound, fmt.Sprintf("capture %s has no %s file", d.ID, k))
			return
		}
		f, ok := s.diagFile(w, r, d, name)
		if !ok {
			return
		}
		files = append(files, f)
	}
	out, err := diagParse(kind, files)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func diagParse(kind string, files []*os.File) (any, error) {
	switch kind {
	case "status":
		sr, err := parse.Mysqladmin(files[0])
		if err != nil {
			return nil, err
		}
		return seriesView(sr, parse.MySQLPresets, func(n string) bool { return !parse.MySQLGauge(n) }), nil
	case "serverstatus":
		sr, err := parse.ServerStatusSeries(files[0])
		if err != nil {
			return nil, err
		}
		return seriesView(sr, parse.MongoPresets, parse.MongoCounter), nil
	case "processlist", "innodb-trx", "lock-waits":
		pages, err := parse.SplitPages(files[0])
		if err != nil {
			return nil, err
		}
		out := make([]DiagPage, 0, len(pages))
		for _, p := range pages {
			rows := parse.Vertical(p.Lines)
			if rows == nil {
				rows = []parse.Row{}
			}
			out = append(out, DiagPage{TS: p.TS, Rows: rows})
		}
		return out, nil
	case "mutex":
		return parse.MutexDeltas(files[0], files[1])
	case "lsof":
		return parse.Lsof(files[0])
	case "currentop":
		return parse.CurrentOps(files[0])
	}
	return nil, fmt.Errorf("kind %q", kind)
}

func seriesView(sr *parse.Series, presets []parse.Preset, counter func(string) bool) DiagSeries {
	has := func(n string) bool { _, ok := sr.Values[n]; return ok }
	v := DiagSeries{Times: sr.Times, Names: sr.Names, Values: map[string][]*float64{}, Counter: map[string]bool{}}
	for n, vals := range sr.Values {
		out := make([]*float64, len(vals))
		for i := range vals {
			if !math.IsNaN(vals[i]) && !math.IsInf(vals[i], 0) {
				out[i] = &vals[i]
			}
		}
		v.Values[n] = out
	}
	for _, p := range presets {
		vars, missing := p.Resolve(has)
		v.Presets = append(v.Presets, DiagPreset{Name: p.Name, Vars: vars, Missing: missing})
	}
	for _, n := range sr.Names {
		if counter(n) {
			v.Counter[n] = true
		}
	}
	return v
}

// handleDeleteDiagCapture: DELETE /v1/diag/captures/{id} removes the bundle (operator; admin
// in prod). The record stays as deleted.
func (s *Server) handleDeleteDiagCapture(w http.ResponseWriter, r *http.Request) {
	d, ok := s.diagCapture(w, r, false)
	if !ok {
		return
	}
	o := opFrom(r)
	need := api.RoleOperator
	if d.Env == api.EnvProd {
		need = api.RoleAdmin
	}
	if !o.can(d.Env, need) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s to delete a capture", need, d.Env))
		return
	}
	if err := s.store.DeleteDiagBlob(r.Context(), d.ID, "삭제: "+o.User, s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	s.diagDropCache(d.ID)
	s.audit(r.Context(), o.User, "diag.delete", d.ID, d.Env, map[string]any{"host": d.Hostname, "engine": d.Engine, "trigger": d.Trigger, "size": d.Size})
	w.WriteHeader(http.StatusNoContent)
}

// handleCreateDiagCapture: POST /v1/diag/captures asks a server for a capture now.
func (s *Server) handleCreateDiagCapture(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var req api.DiagCaptureRequest
	if !readJSON(w, r, &req) {
		return
	}
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil || !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
		return
	}
	params, err := json.Marshal(api.DiagCaptureParams{Engine: req.Engine, RunTimeSec: req.RunTimeSec, Note: strings.TrimSpace(req.Note)})
	if err == nil {
		params, err = prepareDiagParams(params)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	need, _ := policy.ForJob(policy.JobDiagCapture, a.Env, params)
	if !o.can(a.Env, need.MinRole) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s for a diagnostic capture", need.MinRole, a.Env))
		return
	}
	now := s.now()
	nb := now.Add(10 * time.Minute)
	j := api.Job{ID: newID("j-", now), Type: policy.JobDiagCapture, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now, NotAfter: &nb}
	if err := s.store.CreateJob(ctx, j); err != nil {
		s.storeErr(w, err)
		return
	}
	s.notify.notify(a.ID)
	s.audit(ctx, o.User, "job.create", j.ID, a.Env, map[string]any{"type": j.Type, "host": a.Hostname, "params": j.Params})
	writeJSON(w, http.StatusCreated, j)
}

// prepareDiagParams checks diag_capture params (POST /v1/jobs, schedules and the route above).
func prepareDiagParams(raw json.RawMessage) (json.RawMessage, error) {
	var p api.DiagCaptureParams
	dec := json.NewDecoder(bytesReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("diag_capture params: %w", err)
	}
	p.Note = strings.TrimSpace(p.Note)
	switch {
	case !validDiagEngine(p.Engine):
		return nil, errors.New("diag_capture: engine mysql or mongodb")
	case p.RunTimeSec != 0 && (p.RunTimeSec < 5 || p.RunTimeSec > api.DiagMaxRunTimeSec):
		return nil, fmt.Errorf("diag_capture: run_time_sec 0 (the policy's) or 5..%d", api.DiagMaxRunTimeSec)
	case utf8.RuneCountInString(p.Note) > 500:
		return nil, errors.New("diag_capture: note at most 500 characters")
	}
	return json.Marshal(p)
}

// ---------- policies ----------

// diagEngines are the engines a server's inventory reports; with none known, both.
func diagEngines(a api.Agent) []string {
	var out []string
	if a.Inventory != nil {
		for _, in := range a.Inventory.Instances {
			if validDiagEngine(in.Engine) && !containsStr(out, in.Engine) {
				out = append(out, in.Engine)
			}
		}
	}
	sort.Strings(out)
	return out
}

func containsStr(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// handleListDiagPolicies: GET /v1/diag/policies[?host=] is every engine's policy of the servers
// the caller sees (the default where none was set).
func (s *Server) handleListDiagPolicies(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	stored, err := s.store.ListDiagPolicies(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byKey := map[[3]string]api.DiagPolicy{}
	for _, p := range stored {
		byKey[[3]string{string(p.Env), p.Hostname, p.Engine}] = p
	}
	host := r.URL.Query().Get("host")
	out := []api.DiagPolicy{}
	for _, a := range agents {
		if !o.can(a.Env, api.RoleViewer) || (host != "" && a.Hostname != host) {
			continue
		}
		engines := diagEngines(a)
		for _, e := range []string{api.EngineMongoDB, api.EngineMySQL} {
			p, ok := byKey[[3]string{string(a.Env), a.Hostname, e}]
			if !ok && !containsStr(engines, e) {
				continue
			}
			if !ok {
				p = api.DefaultDiagPolicy(a.Env, a.Hostname, e)
			}
			out = append(out, p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return envRank(out[i].Env) < envRank(out[j].Env)
		}
		if out[i].Hostname != out[j].Hostname {
			return out[i].Hostname < out[j].Hostname
		}
		return out[i].Engine < out[j].Engine
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) diagPolicyAgent(w http.ResponseWriter, r *http.Request) (api.Agent, string, bool) {
	o := opFrom(r)
	a, err := s.store.GetAgentByHostname(r.Context(), r.PathValue("host"))
	if err != nil || !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+r.PathValue("host"))
		return a, "", false
	}
	eng := r.URL.Query().Get("engine")
	if !validDiagEngine(eng) {
		writeErr(w, http.StatusBadRequest, "engine: mysql or mongodb")
		return a, "", false
	}
	return a, eng, true
}

// handleGetDiagPolicy: GET /v1/diag/policies/{host}?engine=
func (s *Server) handleGetDiagPolicy(w http.ResponseWriter, r *http.Request) {
	a, eng, ok := s.diagPolicyAgent(w, r)
	if !ok {
		return
	}
	p, err := s.effectiveDiagPolicy(r.Context(), a.Env, a.Hostname, eng)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handlePutDiagPolicy: PUT /v1/diag/policies/{host}?engine= (operator)
func (s *Server) handlePutDiagPolicy(w http.ResponseWriter, r *http.Request) {
	a, eng, ok := s.diagPolicyAgent(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	var p api.DiagPolicy
	if !readJSON(w, r, &p) {
		return
	}
	if !o.can(a.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s to change a diagnostic policy", a.Env))
		return
	}
	if (p.Env != "" && p.Env != a.Env) || (p.Hostname != "" && p.Hostname != a.Hostname) || (p.Engine != "" && p.Engine != eng) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("the policy is of %s %s %s", a.Env, a.Hostname, eng))
		return
	}
	p.Env, p.Hostname, p.Engine, p.Builtin = a.Env, a.Hostname, eng, false
	if err := p.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	old, err := s.effectiveDiagPolicy(ctx, a.Env, a.Hostname, eng)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	p.UpdatedBy, p.UpdatedAt = o.User, s.now()
	if err := s.store.PutDiagPolicy(ctx, p); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "diag.policy", a.Hostname, a.Env, map[string]any{"policy": p, "before": old})
	writeJSON(w, http.StatusOK, p)
}
