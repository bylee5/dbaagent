package server

import (
	"encoding/json"
	"net/http"
	"sort"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// The config apply page (docs/config-apply.md 10): a config_apply job for one engine of one
// server, confirmed in a dialog. POST /v1/jobs repeats every check.

type configApplyView struct {
	Hosts   []njHost
	Host    string
	Engine  string
	Rules   string // "env|restart" → webRule
	Presets string // name → {engine, set}
	User    string
	CanAny  bool
}

// configApplyEngines are the engines config_apply handles.
var configApplyEngines = map[string]bool{api.EngineMySQL: true, api.EnginePostgreSQL: true,
	api.EngineMongoDB: true, api.EngineMSSQL: true}

// configRules answers policy.ForJob for config_apply in every env, with and without restart.
func configRules(o operator) string {
	out := map[string]webRule{}
	for _, env := range allEnvs {
		for _, restart := range []bool{false, true} {
			p, _ := json.Marshal(api.ConfigApplyParams{Engine: api.EngineMySQL, Set: map[string]string{"x": "1"}, Restart: restart})
			req, err := policy.ForJob(policy.JobConfigApply, env, p)
			r := webRule{Role: req.MinRole, Confirm: req.NeedConfirm}
			if err != nil {
				r.Err = err.Error()
			} else {
				r.OK = o.can(env, req.MinRole)
			}
			k := string(env) + "|false"
			if restart {
				k = string(env) + "|true"
			}
			out[k] = r
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (s *Server) handleConfigApplyPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := opFrom(r)
	pre, _ := json.Marshal(api.ConfigPresets)
	v := configApplyView{Host: q.Get("host"), Engine: q.Get("engine"), Rules: configRules(o), Presets: string(pre), User: o.User}
	for _, e := range allEnvs {
		if o.can(e, api.RoleOperator) {
			v.CanAny = true
		}
	}
	var agents []api.Agent
	_ = s.apiGet(r, "/v1/agents", &agents)
	for _, a := range agents {
		if a.Inventory == nil {
			continue
		}
		for _, in := range a.Inventory.Instances {
			if configApplyEngines[in.Engine] && in.Managed {
				v.Hosts = append(v.Hosts, njHost{Host: a.Hostname, Env: a.Env, Offline: a.OfflineSince != nil,
					Engine: in.Engine, Version: in.Version})
			}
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
	s.render(w, http.StatusOK, "layout", "configapply", s.appPage(r, "/servers", v))
}
