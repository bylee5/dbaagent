package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// conf backup, step 1 (docs/conf-backup-redesign.md 5, 4.2): a policy per server, off until
// someone turns it on, and manual conf backups. The copies themselves are written by the
// agents (configwatch); the controller records each one it is told about (conf_copies).

// effectiveConfPolicy is the server's stored policy, else the default (off).
func (s *Server) effectiveConfPolicy(ctx context.Context, env api.Env, host string) (api.ConfPolicy, error) {
	p, err := s.store.GetConfPolicy(ctx, host)
	if errors.Is(err, store.ErrNotFound) {
		return api.DefaultConfPolicy(env, host), nil
	}
	return p, err
}

// maxConfFileRules bounds the per-file rules of a server (a glob may name many files).
const maxConfFileRules = 500

// normConfFileRules drops the rules that change nothing and sorts the rest by path.
func normConfFileRules(rs []api.ConfFileRule) []api.ConfFileRule {
	var out []api.ConfFileRule
	for _, r := range rs {
		r.Path = strings.TrimSpace(r.Path)
		if !r.Empty() {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func validConfNotify(n string) bool {
	switch n {
	case api.ConfNotifyDefault, api.ConfNotifyOff, api.ConfNotifyInfo, api.ConfNotifyWarning:
		return true
	}
	return false
}

func validConfFileRules(rs []api.ConfFileRule) error {
	if len(rs) > maxConfFileRules {
		return fmt.Errorf("files: at most %d rules", maxConfFileRules)
	}
	seen := map[string]bool{}
	for _, r := range rs {
		switch {
		case !strings.HasPrefix(r.Path, "/") || len(r.Path) > 500 || strings.ContainsAny(r.Path, "\n\t"):
			return fmt.Errorf("files: %q: an absolute path of at most 500 characters", r.Path)
		case seen[r.Path]:
			return fmt.Errorf("files: %s: two rules", r.Path)
		case !validConfNotify(r.Notify):
			return fmt.Errorf("files: %s: notify must be empty (the server's), off, info or warning", r.Path)
		case r.KeepDays < 0 || r.KeepDays > 3650:
			return fmt.Errorf("files: %s: keep_days must be 0 (the server's) or 1..3650", r.Path)
		case r.KeepMin < 0 || r.KeepMin > 1000:
			return fmt.Errorf("files: %s: keep_min must be 0 (the server's) or 1..1000", r.Path)
		}
		seen[r.Path] = true
	}
	return nil
}

func validConfPolicy(p api.ConfPolicy) error {
	if err := validConfFileRules(p.Files); err != nil {
		return err
	}
	switch {
	case !p.Env.Valid():
		return fmt.Errorf("invalid env %q", p.Env)
	case !hostnameRe.MatchString(p.Hostname):
		return fmt.Errorf("invalid hostname %q", p.Hostname)
	case p.IntervalMin < 1 || p.IntervalMin > 60:
		return errors.New("interval_min must be 1..60")
	case p.KeepDays < 1 || p.KeepDays > 3650:
		return errors.New("keep_days must be 1..3650")
	case p.KeepMin < 1 || p.KeepMin > 1000:
		return errors.New("keep_min must be 1..1000")
	case len(p.Off) > 50 || len(p.ExtraPaths) > 50 || len(p.ExtraKeys) > 50:
		return errors.New("off, extra_paths and extra_keys hold at most 50 entries each")
	}
	for _, o := range p.Off {
		if o == catalog.ExtraPackage || !confPackage(o) {
			return fmt.Errorf("off: %q is not a package with conf files (%s)", o, strings.Join(catalog.ConfPackages(), ", "))
		}
	}
	for _, x := range p.ExtraPaths {
		if len(x) > 400 {
			return fmt.Errorf("extra_paths: %.40s…: too long", x)
		}
		if why := configfile.Forbidden(x); why != "" {
			return fmt.Errorf("extra_paths: %s: %s", x, why)
		}
	}
	for _, k := range p.ExtraKeys {
		if k == "" || len(k) > 64 || strings.ContainsAny(k, " \t\n=:") {
			return fmt.Errorf("extra_keys: %q: a key fragment of 1..64 characters, no spaces, = or :", k)
		}
	}
	if !validConfNotify(p.Notify) {
		return errors.New("notify must be empty (default), off, info or warning")
	}
	return p.CheckLocation()
}

// normConfLocation spells the location fields the one way they are stored: the agents' bucket
// is no storage name, and the defaults are written out.
func normConfLocation(p api.ConfPolicy) api.ConfPolicy {
	p.Storage = strings.TrimSpace(p.Storage)
	if p.Storage == api.DefaultStorage {
		p.Storage = ""
	}
	p.Location = p.LocationOf()
	p.LocalPath = strings.TrimRight(strings.TrimSpace(p.LocalPath), "/")
	if p.Location == api.LocationS3 {
		p.LocalPath, p.LocalKeep, p.LocalMaxMB = "", 0, 0
	}
	p.Resolved = nil
	return p
}

// checkConfStorage says whether the policy's S3 storage exists.
func (s *Server) checkConfStorage(ctx context.Context, p api.ConfPolicy) error {
	if p.Storage == "" {
		return nil
	}
	if _, err := s.resolveStorage(ctx, p.Storage); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	return nil
}

// confPolicyRole is the role a policy change needs: operator, admin to turn it off in prod.
func confPolicyRole(env api.Env, old, p api.ConfPolicy) api.Role {
	if env != api.EnvProd {
		return api.RoleOperator
	}
	if old.Enabled && !p.Enabled {
		return api.RoleAdmin
	}
	for _, o := range p.Off { // fewer files watched (docs/conf-backup-redesign.md 5.3)
		if !slices.Contains(old.Off, o) {
			return api.RoleAdmin
		}
	}
	for _, r := range p.Files { // a file turned off (5.5)
		if r.Off && !old.FileOff(r.Path) {
			return api.RoleAdmin
		}
	}
	return api.RoleOperator
}

func (s *Server) handleAgentConfPolicy(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	p, err := s.effectiveConfPolicy(r.Context(), a.Env, a.Hostname)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	// the named storage, for the agent to reach it (docs/conf-backup-redesign.md 8)
	if p.Storage != "" && p.LocationOf() != api.LocationLocal {
		if p.Resolved, err = s.resolveStorage(r.Context(), p.Storage); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, p)
}

// handleListConfPolicies: GET /v1/conf-policies[?host=] lists every server the caller can see
// with its policy (the default, builtin, when none was set).
func (s *Server) handleListConfPolicies(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	stored, err := s.store.ListConfPolicies(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byHost := map[string]api.ConfPolicy{}
	for _, p := range stored {
		byHost[p.Hostname] = p
	}
	host := r.URL.Query().Get("host")
	out := []api.ConfPolicy{}
	for _, a := range agents {
		if !o.can(a.Env, api.RoleViewer) || (host != "" && a.Hostname != host) {
			continue
		}
		p, ok := byHost[a.Hostname]
		if !ok {
			p = api.DefaultConfPolicy(a.Env, a.Hostname)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return envRank(out[i].Env) < envRank(out[j].Env)
		}
		return out[i].Hostname < out[j].Hostname
	})
	writeJSON(w, http.StatusOK, out)
}

// putConfPolicy checks and stores one policy for o; it returns the HTTP status of a refusal.
func (s *Server) putConfPolicy(ctx context.Context, o operator, p api.ConfPolicy) (api.ConfPolicy, int, error) {
	a, err := s.store.GetAgentByHostname(ctx, p.Hostname)
	if err != nil || !o.can(a.Env, api.RoleViewer) {
		return p, http.StatusNotFound, fmt.Errorf("no agent registered for host %s", p.Hostname)
	}
	if p.Env == "" {
		p.Env = a.Env
	}
	if p.Env != a.Env {
		return p, http.StatusBadRequest, fmt.Errorf("%s is in %s, not %s", p.Hostname, a.Env, p.Env)
	}
	p.Builtin = false
	p.Files = normConfFileRules(p.Files)
	p = normConfLocation(p)
	if err := validConfPolicy(p); err != nil {
		return p, http.StatusBadRequest, err
	}
	if err := s.checkConfStorage(ctx, p); err != nil {
		return p, http.StatusBadRequest, err
	}
	old, err := s.effectiveConfPolicy(ctx, a.Env, a.Hostname)
	if err != nil {
		return p, http.StatusInternalServerError, err
	}
	if need := confPolicyRole(a.Env, old, p); !o.can(a.Env, need) {
		return p, http.StatusForbidden, fmt.Errorf("%s role required in %s to change the file backup of %s%s", need, a.Env, a.Hostname,
			map[bool]string{true: " (turning it or a file off)", false: ""}[need == api.RoleAdmin])
	}
	p.UpdatedBy, p.UpdatedAt = o.User, s.now()
	if err := s.store.PutConfPolicy(ctx, p); err != nil {
		return p, http.StatusInternalServerError, err
	}
	s.audit(ctx, o.User, "conf_policy.put", p.Hostname, p.Env, map[string]any{"policy": p, "before": old})
	return p, http.StatusOK, nil
}

// handlePutConfPolicy: PUT /v1/conf-policies sets one server's policy.
func (s *Server) handlePutConfPolicy(w http.ResponseWriter, r *http.Request) {
	var p api.ConfPolicy
	if !readJSON(w, r, &p) {
		return
	}
	got, status, err := s.putConfPolicy(r.Context(), opFrom(r), p)
	if err != nil {
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// confPolicyFields are the fields an apply sets when it names none; off, extra_paths,
// extra_keys and files replace the servers' lists only when named.
var (
	confPolicyFields    = []string{"enabled", "interval_min", "keep_days", "keep_min", "notify"}
	confPolicyAllFields = append(slices.Clone(confPolicyFields), "off", "extra_paths", "extra_keys", "files",
		"location", "storage", "local_path", "local_keep", "local_max_mb")
)

// handleApplyConfPolicy: POST /v1/conf-policies/apply sets some fields on several servers. Every
// server is checked first; nothing is stored unless all of them may be changed.
func (s *Server) handleApplyConfPolicy(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var req api.ConfPolicyApply
	if !readJSON(w, r, &req) {
		return
	}
	fields := req.Fields
	if len(fields) == 0 {
		fields = confPolicyFields
	}
	for _, f := range fields {
		if !slices.Contains(confPolicyAllFields, f) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown field %q (fields: %s)", f, strings.Join(confPolicyAllFields, ", ")))
			return
		}
	}
	if len(req.Hosts) == 0 || len(req.Hosts) > 500 {
		writeErr(w, http.StatusBadRequest, "hosts: 1..500 servers")
		return
	}
	var next []api.ConfPolicy
	for _, h := range req.Hosts {
		a, err := s.store.GetAgentByHostname(ctx, h)
		if err != nil || !o.can(a.Env, api.RoleViewer) {
			writeErr(w, http.StatusNotFound, "no agent registered for host "+h)
			return
		}
		old, err := s.effectiveConfPolicy(ctx, a.Env, a.Hostname)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		p := old
		for _, f := range fields {
			switch f {
			case "enabled":
				p.Enabled = req.Policy.Enabled
			case "interval_min":
				p.IntervalMin = req.Policy.IntervalMin
			case "keep_days":
				p.KeepDays = req.Policy.KeepDays
			case "keep_min":
				p.KeepMin = req.Policy.KeepMin
			case "notify":
				p.Notify = req.Policy.Notify
			case "off":
				p.Off = req.Policy.Off
			case "extra_paths":
				p.ExtraPaths = req.Policy.ExtraPaths
			case "extra_keys":
				p.ExtraKeys = req.Policy.ExtraKeys
			case "files":
				p.Files = req.Policy.Files
			case "location":
				p.Location = req.Policy.Location
			case "storage":
				p.Storage = req.Policy.Storage
			case "local_path":
				p.LocalPath = req.Policy.LocalPath
			case "local_keep":
				p.LocalKeep = req.Policy.LocalKeep
			case "local_max_mb":
				p.LocalMaxMB = req.Policy.LocalMaxMB
			}
		}
		p.Files = normConfFileRules(p.Files)
		p = normConfLocation(p)
		if err := validConfPolicy(p); err != nil {
			writeErr(w, http.StatusBadRequest, h+": "+err.Error())
			return
		}
		if err := s.checkConfStorage(ctx, p); err != nil {
			writeErr(w, http.StatusBadRequest, h+": "+err.Error())
			return
		}
		if need := confPolicyRole(a.Env, old, p); !o.can(a.Env, need) {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("%s: %s role required in %s", h, need, a.Env))
			return
		}
		next = append(next, p)
	}
	out := []api.ConfPolicy{}
	for _, p := range next {
		got, status, err := s.putConfPolicy(ctx, o, p)
		if err != nil {
			writeErr(w, status, err.Error())
			return
		}
		out = append(out, got)
	}
	writeJSON(w, http.StatusOK, out)
}

// errNoConfNote refuses a manual conf backup without a note.
var errNoConfNote = errors.New("note is required: say why the file backup is taken")

// handleCreateConfBackup: POST /v1/conf/backups takes a manual conf backup of a server: a
// conf_set and the conf_backup job that copies every watched file into it.
func (s *Server) handleCreateConfBackup(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	var req api.ConfBackupRequest
	if !readJSON(w, r, &req) {
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	switch {
	case req.Note == "":
		writeErr(w, http.StatusBadRequest, errNoConfNote.Error())
		return
	case utf8.RuneCountInString(req.Note) > 500:
		writeErr(w, http.StatusBadRequest, "note: at most 500 characters")
		return
	}
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil || !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
		return
	}
	if !o.can(a.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("operator role required in %s for a file backup", a.Env))
		return
	}
	now := s.now()
	cs := api.ConfSet{ID: newID("cb-", now), Env: a.Env, Hostname: a.Hostname, Note: req.Note,
		JobID: newID("j-", now), CreatedBy: o.User, CreatedAt: now}
	params, _ := json.Marshal(api.ConfBackupParams{SetID: cs.ID, Note: cs.Note})
	if err := s.store.CreateConfSet(ctx, cs); err != nil {
		s.storeErr(w, err)
		return
	}
	j := api.Job{ID: cs.JobID, Type: policy.JobConfBackup, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
		Params: params, State: api.JobPending, CreatedBy: o.User, CreatedAt: now}
	if err := s.store.CreateJob(ctx, j); err != nil {
		_ = s.store.MarkConfSetDeleted(ctx, cs.ID, o.User, now) // no job: no copies will come
		s.storeErr(w, err)
		return
	}
	s.notify.notify(a.ID)
	s.audit(ctx, o.User, "conf.backup", cs.ID, a.Env, map[string]any{"host": a.Hostname, "note": cs.Note, "job_id": j.ID})
	w.Header().Set("X-Job-ID", j.ID)
	writeJSON(w, http.StatusCreated, cs)
}

// withCopies fills in the copies of a manual conf backup.
func (s *Server) withCopies(ctx context.Context, cs api.ConfSet) (api.ConfSet, error) {
	cps, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{SetID: cs.ID})
	if err != nil {
		return cs, err
	}
	// oldest file name first is easier to read
	sort.Slice(cps, func(i, j int) bool { return cps[i].Path < cps[j].Path })
	cs.Copies = cps
	return cs, nil
}

// handleListConfBackups: GET /v1/conf/backups[?host=&env=&deleted=1&limit=]
func (s *Server) handleListConfBackups(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.ConfSetFilter{Hostname: q.Get("host"), Env: api.Env(q.Get("env")), Live: q.Get("deleted") != "1"}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		f.Limit = n
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 200
	}
	sets, err := s.store.ListConfSets(r.Context(), f)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.ConfSet{}
	for _, cs := range sets {
		if !o.can(cs.Env, api.RoleViewer) {
			continue
		}
		cs, err := s.withCopies(r.Context(), cs)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		out = append(out, cs)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetConfBackup(w http.ResponseWriter, r *http.Request) {
	cs, err := s.store.GetConfSet(r.Context(), r.PathValue("id"))
	if err != nil || !opFrom(r).can(cs.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no such file backup")
		return
	}
	if cs, err = s.withCopies(r.Context(), cs); err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cs)
}

// confDeleteRole is the role deleting a manual conf backup needs (D4: like manual backups).
func confDeleteRole(env api.Env) api.Role {
	if env == api.EnvProd {
		return api.RoleAdmin
	}
	return api.RoleOperator
}

// handleDeleteConfBackup: DELETE /v1/conf/backups/{id} removes a manual conf backup and its
// copies: the S3 ones now, the local ones by a conf_delete job on the host.
func (s *Server) handleDeleteConfBackup(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	cs, err := s.store.GetConfSet(ctx, r.PathValue("id"))
	if err != nil || !o.can(cs.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no such file backup")
		return
	}
	if need := confDeleteRole(cs.Env); !o.can(cs.Env, need) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s to delete a file backup", need, cs.Env))
		return
	}
	if cs.DeletedAt != nil {
		writeErr(w, http.StatusConflict, "already deleted")
		return
	}
	cps, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{SetID: cs.ID, Live: true})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byStorage := map[string][]string{}
	var local []api.ConfDeleteRef
	n := 0
	for _, c := range cps {
		if c.Kind != api.ConfManual {
			continue
		}
		n++
		if c.HasS3() {
			byStorage[c.Storage] = append(byStorage[c.Storage], c.Key)
		}
		if c.HasLocal() {
			local = append(local, api.ConfDeleteRef{Key: c.Key, Dir: c.LocalPath})
		}
	}
	for _, name := range sortedKeys(byStorage) {
		keys := byStorage[name]
		b, err := s.storeOf(ctx, api.ManifestCopy{Location: api.LocationS3, Storage: name})
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if err := b.Delete(ctx, keys); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		if err := s.store.MarkConfCopiesGone(ctx, keys, api.LocationS3, s.now()); err != nil {
			s.storeErr(w, err)
			return
		}
	}
	jobID := ""
	if len(local) > 0 {
		a, err := s.store.GetAgentByHostname(ctx, cs.Hostname)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		j, err := s.confDeleteJob(ctx, a, local, o.User)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		jobID = j.ID
		w.Header().Set("X-Job-ID", j.ID)
	}
	if err := s.store.MarkConfSetDeleted(ctx, cs.ID, o.User, s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "conf.backup.delete", cs.ID, cs.Env, map[string]any{"host": cs.Hostname, "note": cs.Note, "objects": n,
		"local": len(local), "job_id": jobID})
	got, _ := s.store.GetConfSet(ctx, cs.ID)
	writeJSON(w, http.StatusOK, got)
}

// handleListConfFiles: GET /v1/conf/files?host= lists the files of a host the controller has
// copies of, engines' files first; an engine the host runs is listed even before its first
// recorded copy (copies made before conf backup are not recorded).
func (s *Server) handleListConfFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := s.store.GetAgentByHostname(ctx, r.URL.Query().Get("host"))
	if err != nil || !opFrom(r).can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+r.URL.Query().Get("host"))
		return
	}
	cps, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{Hostname: a.Hostname, Live: true, All: true})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byPath := map[string]*api.ConfFile{}
	var out []*api.ConfFile
	for _, c := range cps { // newest first: the first copy of a path is its last
		f := byPath[c.Path]
		if f == nil {
			pkg := c.Package
			if pkg == "" {
				pkg = c.Engine
			}
			f = &api.ConfFile{Package: pkg, Path: c.Path, Engine: c.Engine, Last: c.DetectedAt, Change: c.Change, Deleted: c.Change == api.ConfigDeleted}
			byPath[c.Path] = f
			out = append(out, f)
		}
		f.Copies++
	}
	if a.Inventory != nil {
		for _, t := range a.Inventory.ConfFiles { // what the agent can copy (5.5)
			f := byPath[t.Path]
			if f == nil {
				f = &api.ConfFile{Package: t.Package, Path: t.Path, Engine: t.Engine}
				byPath[t.Path] = f
				out = append(out, f)
			}
			f.Format, f.Reported, f.Missing = t.Format, true, t.Missing
		}
		for _, in := range a.Inventory.Instances {
			found := false
			for _, f := range out {
				found = found || f.Engine == in.Engine
			}
			if !found && configfile.Name(in.Engine) != "" {
				out = append(out, &api.ConfFile{Package: in.Engine, Engine: in.Engine})
			}
		}
	}
	if pol, err := s.effectiveConfPolicy(ctx, a.Env, a.Hostname); err == nil {
		for _, f := range out {
			if f.Path != "" {
				f.Rule = pol.Rule(f.Path)
			}
		}
	}
	rank := map[string]int{}
	for i, p := range catalog.ConfPackages() {
		rank[p] = i
	}
	rank[catalog.ExtraPackage] = len(rank)
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Engine != "") != (out[j].Engine != "") {
			return out[i].Engine != ""
		}
		if rank[out[i].Package] != rank[out[j].Package] {
			return rank[out[i].Package] < rank[out[j].Package]
		}
		return out[i].Path < out[j].Path
	})
	res := make([]api.ConfFile, len(out))
	for i, f := range out {
		res[i] = *f
	}
	writeJSON(w, http.StatusOK, res)
}
