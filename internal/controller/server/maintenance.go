package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/change"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Server maintenance (docs/server-maintenance.md): version lists from the inventory, the
// pending maintenance of a server, recommended versions and the automatic minor upgrade.

// autoUser creates the changes of the automatic minor upgrade.
const autoUser = "auto"

// Automatic minor upgrade timing (docs/server-maintenance.md 7): the change is made this long
// before the window starts, and an env waits this long per rank after the recommendation was
// set (stg 3 days, prod 6 days), and until every server of the env before it has the version.
const (
	autoLead = time.Hour
	autoSoak = 3 * 24 * time.Hour
)

type recKey struct{ program, repo string }

func (s *Server) recommendations(ctx context.Context) (map[recKey]api.Recommendation, error) {
	rs, err := s.store.ListRecommendations(ctx)
	if err != nil {
		return nil, err
	}
	out := map[recKey]api.Recommendation{}
	for _, r := range rs {
		out[recKey{r.Program, r.Repo}] = r
	}
	return out, nil
}

func (s *Server) envAutoUpgrade(ctx context.Context) (map[api.Env]bool, error) {
	es, err := s.store.ListEnvAutoUpgrade(ctx)
	if err != nil {
		return nil, err
	}
	out := map[api.Env]bool{}
	for _, e := range es {
		out[e.Env] = e.Enabled
	}
	return out, nil
}

// autoOn reports whether the automatic minor upgrade applies to the server.
func autoOn(a api.Agent, envAuto map[api.Env]bool) bool {
	return a.AutoUpgrade == api.AutoUpgradeOn || (a.AutoUpgrade == "" && envAuto[a.Env])
}

// programRepo is the repository a program's versions come from: the installed major's for an
// engine, "" for an engine that is not installed.
func programRepo(p change.Program) string {
	if p.Kind == change.KindEngine {
		if p.Installed == "" {
			return ""
		}
		return engineRepo(p.Name, p.Installed)
	}
	return p.Repo
}

// programPackage is the RPM of a program.
func programPackage(p change.Program) string {
	switch p.Kind {
	case change.KindEngine, change.KindTool:
		return p.Name
	case change.KindAgent:
		return catalog.AgentPackage
	}
	if x, ok := catalog.ExporterByName(p.Name); ok {
		return x.Package
	}
	return p.Name
}

// repoVersions are the builds the host's agent listed for pkg, oldest first.
func repoVersions(a api.Agent, pkg string) ([]string, time.Time) {
	if a.Inventory == nil {
		return nil, time.Time{}
	}
	for _, p := range a.Inventory.Packages {
		if p.Name == pkg {
			return p.Versions, p.VersionsAt
		}
	}
	for _, p := range a.Inventory.Available {
		if p.Name == pkg {
			return p.Versions, p.VersionsAt
		}
	}
	return nil, time.Time{}
}

// usage counts the servers running each build: package → EVR → env → servers.
type usage map[string]map[string]map[api.Env]int

func fleetUsage(fleet []api.Agent) usage {
	u := usage{}
	for _, a := range fleet {
		if a.Inventory == nil {
			continue
		}
		for _, p := range a.Inventory.Packages {
			if u[p.Name] == nil {
				u[p.Name] = map[string]map[api.Env]int{}
			}
			if u[p.Name][p.EVR] == nil {
				u[p.Name][p.EVR] = map[api.Env]int{}
			}
			u[p.Name][p.EVR][a.Env]++
		}
	}
	return u
}

// nevraOf splits "E:V-R".
func nevraOf(name, evr string) pkgmgr.NEVRA {
	n := pkgmgr.NEVRA{Name: name}
	if e, rest, ok := strings.Cut(evr, ":"); ok {
		n.Epoch, evr = e, rest
	}
	if i := strings.LastIndexByte(evr, '-'); i >= 0 {
		n.Version, n.Release = evr[:i], evr[i+1:]
	} else {
		n.Version = evr
	}
	return n
}

// toolBuilds are the builds of the rule's backup tool the host knows of: installed, and in the
// tool's repository.
func toolBuilds(a api.Agent, r api.CompatRule) []pkgmgr.NEVRA {
	if a.Inventory == nil {
		return nil
	}
	var out []pkgmgr.NEVRA
	for _, p := range a.Inventory.Packages {
		if p.Name != r.ToolPackage {
			continue
		}
		out = append(out, nevraOf(p.Name, p.EVR))
		if t, ok := catalog.ToolByPackage(p.Name); ok && t.Repo == r.ToolRepo {
			for _, v := range p.Versions {
				out = append(out, nevraOf(p.Name, v))
			}
		}
	}
	for _, p := range a.Inventory.Available {
		if p.Name == r.ToolPackage && p.Repo == r.ToolRepo {
			for _, v := range p.Versions {
				out = append(out, nevraOf(p.Name, v))
			}
		}
	}
	return out
}

// versionLists are the server's version lists (docs/server-maintenance.md 5), one per
// program whose repository the agent listed.
func versionLists(a api.Agent, use usage, recs map[recKey]api.Recommendation, rules []api.CompatRule) []api.VersionList {
	var out []api.VersionList
	for _, p := range change.Programs(a) {
		repo := programRepo(p)
		pkg := programPackage(p)
		vs, at := repoVersions(a, pkg)
		if repo == "" || len(vs) == 0 {
			continue
		}
		rec := recs[recKey{p.Name, repo}]
		l := api.VersionList{Program: p.Name, Repo: repo, Installed: p.Installed, At: at}
		backed := p.Kind == change.KindEngine && catalog.BackedUp[pkg]
		for i := len(vs) - 1; i >= 0; i-- {
			evr := vs[i]
			o := api.VersionOption{EVR: evr, Latest: i == len(vs)-1, Recommended: rec.Version == evr,
				Installed: evr == p.Installed, UsedBy: use[pkg][evr]}
			if backed {
				n := nevraOf(pkg, evr)
				if r, ok := pkgmgr.CompatRule(rules, pkg, n.Version); !ok {
					o.Backup = &api.BackupCompat{Reason: fmt.Sprintf("no pkg_compat rule for %s %s (dbactl compat set)", pkg, n.Version)}
				} else if b := toolBuilds(a, r); len(b) > 0 {
					c := pkgmgr.EvaluateCompat(r, n, b)
					o.Backup = &c
				}
			}
			l.Versions = append(l.Versions, o)
		}
		out = append(out, l)
	}
	return out
}

// fleetVersionLists merge the version lists of program over the fleet, one per repository
// (the package page, docs/server-maintenance.md 5). Backup compatibility is left to the
// agents: it depends on each host's tool repository.
func fleetVersionLists(program string, fleet []api.Agent, recs map[recKey]api.Recommendation) []api.VersionList {
	use := fleetUsage(fleet)
	byRepo := map[string]map[string]bool{}
	at := map[string]time.Time{}
	pkg := ""
	for _, a := range fleet {
		for _, p := range change.Programs(a) {
			if p.Name != program {
				continue
			}
			repo := programRepo(p)
			pkg = programPackage(p)
			vs, t := repoVersions(a, pkg)
			if repo == "" || len(vs) == 0 {
				continue
			}
			if byRepo[repo] == nil {
				byRepo[repo] = map[string]bool{}
			}
			for _, v := range vs {
				byRepo[repo][v] = true
			}
			if t.After(at[repo]) {
				at[repo] = t
			}
		}
	}
	var repos []string
	for r := range byRepo {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	var out []api.VersionList
	for _, repo := range repos {
		var vs []string
		for v := range byRepo[repo] {
			vs = append(vs, v)
		}
		sort.Slice(vs, func(i, j int) bool { return pkgmgr.Vercmp(vs[i], vs[j]) > 0 })
		rec := recs[recKey{program, repo}]
		l := api.VersionList{Program: program, Repo: repo, At: at[repo]}
		for i, v := range vs {
			l.Versions = append(l.Versions, api.VersionOption{EVR: v, Latest: i == 0, Recommended: rec.Version == v, UsedBy: use[pkg][v]})
		}
		out = append(out, l)
	}
	return out
}

// pendingItems are the server's pending maintenance (docs/server-maintenance.md 4): the
// upgrades it could take and the ones in its unfinished changes.
func pendingItems(a api.Agent, recs map[recKey]api.Recommendation, active []api.Change) []api.PendingItem {
	out := []api.PendingItem{}
	for _, p := range change.Programs(a) {
		if p.Installed == "" {
			continue
		}
		repo := programRepo(p)
		it := api.PendingItem{Program: p.Name, Kind: p.Kind, Repo: repo, Installed: p.Installed, Latest: p.Latest}
		rec, ok := recs[recKey{p.Name, repo}]
		switch {
		case ok && pkgmgr.Vercmp(p.Installed, rec.Version) < 0:
			it.Target, it.Recommended, it.State = rec.Version, true, api.PendingAvailable
		case p.Latest != "" && pkgmgr.Vercmp(p.Installed, p.Latest) < 0:
			it.Target, it.State = p.Latest, api.PendingAvailable
			if ok {
				it.State = api.PendingNotRecommended
			}
		}
		for _, c := range active {
			for _, ci := range c.Items {
				if ci.Program != p.Name || ci.Action != api.ActionUpdate {
					continue
				}
				nb := c.NotBefore
				it.ChangeID, it.NotBefore = c.ID, &nb
				switch {
				case c.State == api.ChangeRunning:
					it.State = api.PendingRunning
				case c.CreatedBy == autoUser:
					it.State = api.PendingAuto
				default:
					it.State = api.PendingScheduled
				}
				if ci.Version != "" {
					it.Target = ci.Version
					it.Recommended = ok && rec.Version == ci.Version
				}
			}
		}
		if it.State != "" {
			out = append(out, it)
		}
	}
	return out
}

func (s *Server) maintenanceInfo(a api.Agent, envAuto map[api.Env]bool, recs map[recKey]api.Recommendation, active []api.Change, now time.Time) api.MaintenanceInfo {
	w := s.maintWindow(a)
	slot := w.Next(now, kstZone)
	return api.MaintenanceInfo{Hostname: a.Hostname, Window: w.String(), WindowKo: w.Ko(), WindowSet: a.MaintWindow != "",
		NextStart: slot.Start, NextEnd: slot.End, InWindow: slot.Now,
		AutoUpgrade: a.AutoUpgrade, EnvAutoUpgrade: envAuto[a.Env], AutoEffective: autoOn(a, envAuto),
		Pending: pendingItems(a, recs, active)}
}

// visibleAgent finds the host for an operator who has a role in its env.
func (s *Server) visibleAgent(w http.ResponseWriter, r *http.Request, want api.Role) (api.Agent, bool) {
	o := opFrom(r)
	a, err := s.store.GetAgentByHostname(r.Context(), r.PathValue("host"))
	if err != nil {
		s.storeErr(w, err)
		return a, false
	}
	if !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "not found")
		return a, false
	}
	if !o.can(a.Env, want) {
		writeErr(w, http.StatusForbidden, string(want)+" role required in "+string(a.Env))
		return a, false
	}
	return a, true
}

func (s *Server) handleAgentVersions(w http.ResponseWriter, r *http.Request) {
	a, ok := s.visibleAgent(w, r, api.RoleViewer)
	if !ok {
		return
	}
	ctx := r.Context()
	o := opFrom(r)
	all, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	var fleet []api.Agent
	for _, b := range all {
		if o.can(b.Env, api.RoleViewer) {
			fleet = append(fleet, b)
		}
	}
	recs, err := s.recommendations(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	rules, err := s.store.ListCompat(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := versionLists(a, fleetUsage(fleet), recs, rules)
	if out == nil {
		out = []api.VersionList{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAgentMaintenance(w http.ResponseWriter, r *http.Request) {
	a, ok := s.visibleAgent(w, r, api.RoleViewer)
	if !ok {
		return
	}
	ctx := r.Context()
	envAuto, err := s.envAutoUpgrade(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	recs, err := s.recommendations(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	active, err := s.store.ListChanges(ctx, store.ChangeFilter{AgentID: a.ID, Active: true})
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.maintenanceInfo(a, envAuto, recs, active, s.now()))
}

func (s *Server) handleSetAutoUpgrade(w http.ResponseWriter, r *http.Request) {
	a, ok := s.visibleAgent(w, r, api.RoleOperator)
	if !ok {
		return
	}
	o := opFrom(r)
	var req api.AutoUpgradeRequest
	if !readJSON(w, r, &req) {
		return
	}
	mode := req.Mode
	switch mode {
	case api.AutoUpgradeOn, api.AutoUpgradeOff:
	case api.AutoUpgradeEnv, "":
		mode = ""
	default:
		writeErr(w, http.StatusBadRequest, "mode must be on, off or env")
		return
	}
	ctx := r.Context()
	envAuto, err := s.envAutoUpgrade(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	b := a
	b.AutoUpgrade = mode
	if a.Env == api.EnvProd && autoOn(b, envAuto) && !autoOn(a, envAuto) && !o.can(a.Env, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "turning on the automatic upgrade in prod requires admin")
		return
	}
	if err := s.store.SetAutoUpgrade(ctx, a.ID, mode); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "agent.auto_upgrade", a.ID, a.Env, map[string]string{"host": a.Hostname, "from": a.AutoUpgrade, "to": mode})
	writeJSON(w, http.StatusOK, s.maintenanceInfo(b, envAuto, nil, nil, s.now()))
}

func (s *Server) handleListEnvAutoUpgrade(w http.ResponseWriter, r *http.Request) {
	es, err := s.store.ListEnvAutoUpgrade(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	set := map[api.Env]api.EnvAutoUpgrade{}
	for _, e := range es {
		set[e.Env] = e
	}
	out := []api.EnvAutoUpgrade{}
	for _, e := range []api.Env{api.EnvDev, api.EnvStg, api.EnvProd} {
		v, ok := set[e]
		if !ok {
			v = api.EnvAutoUpgrade{Env: e}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSetEnvAutoUpgrade(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	env := api.Env(r.PathValue("env"))
	if !contains([]string{string(api.EnvDev), string(api.EnvStg), string(api.EnvProd)}, string(env)) {
		writeErr(w, http.StatusBadRequest, "env must be dev, stg or prod")
		return
	}
	if !o.can(env, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "admin role required in "+string(env))
		return
	}
	var req api.EnvAutoUpgrade
	if !readJSON(w, r, &req) {
		return
	}
	e := api.EnvAutoUpgrade{Env: env, Enabled: req.Enabled, UpdatedBy: o.User, UpdatedAt: s.now()}
	if err := s.store.SetEnvAutoUpgrade(r.Context(), e); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), o.User, "env.auto_upgrade", string(env), env, map[string]bool{"enabled": e.Enabled})
	writeJSON(w, http.StatusOK, e)
}

func (s *Server) handleListRecommendations(w http.ResponseWriter, r *http.Request) {
	rs, err := s.store.ListRecommendations(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rs)
}

// knownProgram reports whether name is a program a recommendation can be for.
func knownProgram(name string) bool {
	if contains(change.Engines, name) || name == catalog.AgentPackage {
		return true
	}
	if _, ok := catalog.ToolByPackage(name); ok {
		return true
	}
	_, ok := catalog.ExporterByName(name)
	return ok
}

func (s *Server) handlePutRecommendation(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	var req api.RecommendRequest
	if !readJSON(w, r, &req) {
		return
	}
	if !knownProgram(req.Program) {
		writeErr(w, http.StatusBadRequest, "unknown program "+req.Program)
		return
	}
	ctx := r.Context()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	// the builds the agents listed: EVR → repositories
	found := map[string]map[string]bool{}
	for _, a := range agents {
		for _, p := range change.Programs(a) {
			if p.Name != req.Program {
				continue
			}
			repo := programRepo(p)
			vs, _ := repoVersions(a, programPackage(p))
			for _, v := range vs {
				if repo == "" || (req.Repo != "" && repo != req.Repo) || (v != req.Version && shortEVR(v) != req.Version) {
					continue
				}
				if found[v] == nil {
					found[v] = map[string]bool{}
				}
				found[v][repo] = true
			}
		}
	}
	var matches [][2]string
	for v, repos := range found {
		for repo := range repos {
			matches = append(matches, [2]string{v, repo})
		}
	}
	switch {
	case len(matches) == 0:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("no server lists %s %s in its repository (the agents report their repositories every 6 hours)", req.Program, req.Version))
		return
	case len(matches) > 1:
		var names []string
		for _, m := range matches {
			names = append(names, m[0]+" in "+m[1])
		}
		writeErr(w, http.StatusBadRequest, "ambiguous version: "+strings.Join(names, ", ")+"; give the full EVR or the repository")
		return
	}
	now := s.now()
	rec := api.Recommendation{Program: req.Program, Repo: matches[0][1], Version: matches[0][0], SetBy: o.User, SetAt: now}
	recs, err := s.recommendations(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	old, had := recs[recKey{rec.Program, rec.Repo}]
	if had && old.Version == rec.Version {
		rec.SetAt = old.SetAt // set again: resumes a halted one, the waiting days still count from the first time
	}
	if err := s.store.PutRecommendation(ctx, rec); err != nil {
		s.storeErr(w, err)
		return
	}
	for _, e := range allEnvs {
		s.audit(ctx, o.User, "recommend.set", rec.Program+"/"+rec.Repo, e, map[string]string{"version": rec.Version, "from": old.Version})
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleDeleteRecommendation(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	ctx := r.Context()
	program, repo := r.PathValue("program"), r.PathValue("repo")
	if err := s.store.DeleteRecommendation(ctx, program, repo); err != nil {
		s.storeErr(w, err)
		return
	}
	for _, e := range allEnvs {
		s.audit(ctx, o.User, "recommend.clear", program+"/"+repo, e, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// envRank orders envs for the automatic upgrade: dev 0, stg 1, prod 2.
func autoRank(e api.Env) int {
	switch e {
	case api.EnvStg:
		return 1
	case api.EnvProd:
		return 2
	}
	return 0
}

var envOfRank = []api.Env{api.EnvDev, api.EnvStg, api.EnvProd}

// autoItems are the upgrades the automatic minor upgrade makes on a: every installed program
// but the engine whose recommendation is newer, not halted, and due in a's env
// (docs/server-maintenance.md 7). Engines are left to people for now (13 #5).
func autoItems(a api.Agent, fleet []api.Agent, recs map[recKey]api.Recommendation, now time.Time) []api.ChangeItem {
	var items []api.ChangeItem
	rank := autoRank(a.Env)
	for _, p := range change.Programs(a) {
		if p.Kind == change.KindEngine || p.Installed == "" || p.Stopped {
			continue
		}
		repo := programRepo(p)
		rec, ok := recs[recKey{p.Name, repo}]
		if !ok || rec.HaltedAt != nil || pkgmgr.Vercmp(p.Installed, rec.Version) >= 0 {
			continue
		}
		if rank > 0 && !lowerEnvDone(p.Name, repo, rec, envOfRank[rank-1], fleet, now.Sub(rec.SetAt) >= time.Duration(rank)*autoSoak) {
			continue
		}
		items = append(items, api.ChangeItem{Program: p.Name, Action: api.ActionUpdate, Version: rec.Version})
	}
	return items
}

// lowerEnvDone reports whether the env before has the recommended build everywhere and the
// waiting days have passed.
func lowerEnvDone(program, repo string, rec api.Recommendation, lower api.Env, fleet []api.Agent, waited bool) bool {
	if !waited {
		return false
	}
	for _, b := range fleet {
		if b.Env != lower {
			continue
		}
		for _, q := range change.Programs(b) {
			if q.Name == program && q.Installed != "" && programRepo(q) == repo && pkgmgr.Vercmp(q.Installed, rec.Version) < 0 {
				return false
			}
		}
	}
	return true
}

// autoState remembers which windows the automatic upgrade already looked at, so a server
// whose upgrade is blocked is reported once per window.
type autoState struct {
	mu   sync.Mutex
	seen map[string]time.Time // agent ID → window start
}

func (st *autoState) once(agentID string, start time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.seen == nil {
		st.seen = map[string]time.Time{}
	}
	if st.seen[agentID].Equal(start) {
		return false
	}
	st.seen[agentID] = start
	return true
}

// autoUpgradeTick makes the automatic minor upgrade changes: an hour before a server's
// window, one change with every due upgrade (docs/server-maintenance.md 7).
func (s *Server) autoUpgradeTick(ctx context.Context, now time.Time) {
	envAuto, err := s.envAutoUpgrade(ctx)
	if err != nil {
		s.log.Error("auto upgrade: env settings", "err", err)
		return
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.log.Error("auto upgrade: listing agents", "err", err)
		return
	}
	var recs map[recKey]api.Recommendation
	for _, a := range agents {
		if !autoOn(a, envAuto) || a.OfflineSince != nil {
			continue
		}
		slot := s.maintWindow(a).Next(now, kstZone)
		if slot.Now || slot.Start.Sub(now) > autoLead {
			continue
		}
		cs, err := s.store.ListChanges(ctx, store.ChangeFilter{AgentID: a.ID, Limit: 20})
		if err != nil {
			s.log.Error("auto upgrade: listing changes", "host", a.Hostname, "err", err)
			continue
		}
		busy := false
		for _, c := range cs {
			if !api.ChangeDone(c.State) || (c.CreatedBy == autoUser && c.NotBefore.Equal(slot.Start)) {
				busy = true // a change is waiting, or this window had its automatic change (maybe skipped)
			}
		}
		if busy {
			continue
		}
		if recs == nil {
			if recs, err = s.recommendations(ctx); err != nil {
				s.log.Error("auto upgrade: recommendations", "err", err)
				return
			}
		}
		items := autoItems(a, agents, recs, now)
		if len(items) == 0 {
			continue
		}
		req := api.ChangeRequest{Hostname: a.Hostname, Items: items, When: api.ChangeMaintenance}
		p, err := s.planChange(ctx, a, req, now)
		if err == nil && len(p.Blocks) > 0 {
			err = errors.New(strings.Join(p.Blocks, "; "))
		}
		if err != nil {
			if s.autoSeen.once(a.ID, slot.Start) {
				s.log.Warn("auto upgrade blocked", "host", a.Hostname, "err", err)
				s.audit(ctx, autoUser, "change.auto_blocked", a.ID, a.Env, map[string]any{"host": a.Hostname, "items": items, "reason": err.Error()})
			}
			continue
		}
		c, err := s.createChange(ctx, a, req, p, autoUser, now)
		if err != nil {
			if !errors.Is(err, store.ErrConflict) {
				s.log.Error("auto upgrade: creating change", "host", a.Hostname, "err", err)
			}
			continue
		}
		s.log.Info("auto upgrade scheduled", "host", a.Hostname, "change", c.ID, "not_before", c.NotBefore)
	}
}

// haltAutoUpgrade stops the automatic upgrade to the versions of a failed automatic change
// everywhere (docs/server-maintenance.md 7).
func (s *Server) haltAutoUpgrade(ctx context.Context, c api.Change) {
	a, err := s.store.GetAgent(ctx, c.AgentID)
	if err != nil {
		s.log.Error("halting auto upgrade", "change", c.ID, "err", err)
		return
	}
	repos := map[string]string{}
	for _, p := range change.Programs(a) {
		repos[p.Name] = programRepo(p)
	}
	for _, it := range c.Items {
		if it.Version == "" {
			continue
		}
		reason := fmt.Sprintf("automatic change %s on %s %s: %s", c.ID, c.Hostname, c.State, c.Message)
		halted, err := s.store.HaltRecommendation(ctx, it.Program, repos[it.Program], it.Version, reason, s.now())
		if err != nil {
			s.log.Error("halting auto upgrade", "change", c.ID, "program", it.Program, "err", err)
			continue
		}
		if !halted {
			continue
		}
		for _, e := range allEnvs {
			s.audit(ctx, "controller", "recommend.halt", it.Program+"/"+repos[it.Program], e, map[string]string{"version": it.Version, "change": c.ID})
			s.alertAbout(e, it.Program+" "+it.Version, notify.Warning, kUpgradeHalted, "자동 업그레이드를 모든 서버에서 멈췄습니다.\n대상: %s %s\n이유: %s\n조치: 권장 버전을 다시 정하면 다시 시작합니다(%s)",
				it.Program, shortEVR(it.Version), reason, "dbactl recommend set "+it.Program+" "+it.Version)
		}
	}
}
