package server

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// The new job page (docs/webui.md 5.3, 6.3). The form is built in the browser: version lists
// come from pkg_versions jobs, backups from GET /v1/backups. Every check here is repeated by
// POST /v1/jobs, which is what creates the job.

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
		l += " · " + h.Engine + " " + shortEVR(h.Version)
	}
	if h.Offline {
		l += " · 오프라인"
	}
	return l
}

type newJobView struct {
	Type     string
	Types    []string
	Hosts    []njHost
	Host     string // target
	Source   string // restore source
	Backup   string
	Until    string // datetime-local value in KST
	Rules    string
	User     string
	Repos    []string
	CanAny   bool
	AgentPkg string
	Tools    []catalog.Tool
}

var newJobTypes = []string{policy.JobInstall, policy.JobUpdate, policy.JobBackup, policy.JobRestore,
	policy.JobRestoreTest, policy.JobAgentUpdate, policy.JobToolUpdate}

// installRepos are offered for install; any other repository ID can be typed.
var installRepos = []string{"mysql84", "mysql97", "mysql2610", "mongodb80", "mongodb70"}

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

func (s *Server) handleNewJobPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := opFrom(r)
	v := newJobView{Type: q.Get("type"), Types: newJobTypes, Host: q.Get("host"), Source: q.Get("source"),
		Backup: q.Get("backup"), Rules: webRules(o), User: o.User, Repos: installRepos, AgentPkg: catalog.AgentRepo, Tools: catalog.Tools}
	if !webJobTypes[v.Type] || v.Type == policy.JobPkgVersions {
		v.Type = policy.JobUpdate
	}
	if t, err := time.Parse(time.RFC3339, q.Get("until")); err == nil {
		v.Until = t.In(kstZone).Format("2006-01-02T15:04")
	}
	for _, e := range allEnvs {
		if o.can(e, api.RoleOperator) {
			v.CanAny = true
		}
	}
	var agents []api.Agent
	_ = s.apiGet(r, "/v1/agents", &agents)
	for _, a := range agents {
		h := njHost{Host: a.Hostname, Env: a.Env, Offline: a.OfflineSince != nil}
		if a.Inventory != nil && len(a.Inventory.Instances) > 0 {
			in := a.Inventory.Instances[0]
			h.Engine, h.Version, h.Repo = in.Engine, in.Version, engineRepo(in.Engine, in.Version)
		}
		v.Hosts = append(v.Hosts, h)
	}
	sort.Slice(v.Hosts, func(i, j int) bool {
		a, b := v.Hosts[i], v.Hosts[j]
		if a.Env != b.Env {
			return envRank(a.Env) < envRank(b.Env)
		}
		return a.Host < b.Host
	})
	if v.Source == "" && (v.Type == policy.JobRestore || v.Type == policy.JobRestoreTest) {
		v.Source = v.Host
	}
	if v.Host == "" && v.Type == policy.JobRestore {
		v.Host = v.Source
	}
	s.render(w, http.StatusOK, "layout", "jobnew", s.appPage(r, "/jobs", v))
}
