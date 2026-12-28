package server

import (
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// The manual backup page (docs/webui.md 6.3, docs/backup-redesign.md 3.2): it makes a backup
// job. Restores and restore tests are made on the restore page, package jobs by changes and
// rollouts; the old new job address redirects there. POST /v1/jobs repeats every check.

type njHost struct {
	Host    string
	Env     api.Env
	Engine  string // first instance; "" when none
	Version string // its EVR
	Repo    string // repository of its major, for update
	Offline bool
}

// Label is the host's line in a select.
func (h njHost) Label() string {
	l := h.Host + " · " + string(h.Env)
	if h.Engine != "" {
		l += " · " + engineName(h.Engine) + " " + shortEVR(h.Version)
	}
	if h.Offline {
		l += " · 오프라인"
	}
	return l
}

type newBackupView struct {
	Hosts  []njHost // one per engine
	Host   string
	Engine string
	Rules  string
	User   string
	CanAny bool
	// Storages are the named S3 storages a backup can go to
	Storages []string
}

// engineRepo is the repository of a server version's major (the agents' RepoFor):
// mysql 8.4.13 → mysql84, mongodb 8.0.4 → mongodb80.
func engineRepo(engine, evr string) string {
	if i := strings.IndexByte(evr, ':'); i >= 0 {
		evr = evr[i+1:]
	}
	p := strings.SplitN(evr, ".", 3)
	if engine == "" || len(p) < 2 {
		return ""
	}
	return engine + p[0] + p[1]
}

// handleNewJobRedirect: GET /jobs/new, the old new job page, sends a bookmark to where the job
// is made now.
func (s *Server) handleNewJobRedirect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	typ := q.Get("type")
	u := url.Values{}
	set := func(k, v string) {
		if v != "" {
			u.Set(k, v)
		}
	}
	to := "/backups/new"
	switch {
	case typ == policy.JobRestore || typ == policy.JobRestoreTest:
		to = "/restore"
		set("source", q.Get("source"))
		set("backup", q.Get("backup"))
		set("until", q.Get("until"))
		set("host", q.Get("host"))
		if typ == policy.JobRestoreTest {
			u.Set("test", "1")
		}
	case packageJobTypes[typ]:
		to = "/packages"
	default:
		set("host", q.Get("host"))
	}
	if len(u) > 0 {
		to += "?" + u.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) handleNewBackupPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := opFrom(r)
	v := newBackupView{Host: q.Get("host"), Engine: q.Get("engine"), Rules: webRules(o), User: o.User}
	for _, e := range allEnvs {
		if o.can(e, api.RoleOperator) {
			v.CanAny = true
		}
	}
	var sts []api.Storage
	_ = s.apiGet(r, "/v1/storages", &sts)
	for _, st := range sts {
		if !st.Builtin {
			v.Storages = append(v.Storages, st.Name)
		}
	}
	var agents []api.Agent
	_ = s.apiGet(r, "/v1/agents", &agents)
	for _, a := range agents {
		if a.Inventory == nil {
			continue
		}
		// one option per engine: a host may run MySQL and MongoDB side by side
		for _, in := range a.Inventory.Instances {
			v.Hosts = append(v.Hosts, njHost{Host: a.Hostname, Env: a.Env, Offline: a.OfflineSince != nil,
				Engine: in.Engine, Version: in.Version, Repo: engineRepo(in.Engine, in.Version)})
		}
	}
	sort.Slice(v.Hosts, func(i, j int) bool {
		a, b := v.Hosts[i], v.Hosts[j]
		if a.Env != b.Env {
			return envRank(a.Env) < envRank(b.Env)
		}
		if a.Host != b.Host {
			return a.Host < b.Host
		}
		return a.Engine < b.Engine
	})
	s.render(w, http.StatusOK, "layout", "backupnew", s.appPage(r, "/backups", v))
}
