package server

import (
	"encoding/json"
	"errors"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// webRule is policy.ForJob's answer for one case, as the browser needs it to show or disable
// a button and to ask for the confirm name before the API is called. The API checks again.
type webRule struct {
	Role    api.Role `json:"role,omitempty"`
	Confirm bool     `json:"confirm,omitempty"`
	OK      bool     `json:"ok"`            // the caller has the role
	Err     string   `json:"err,omitempty"` // no role may do this (e.g. dev data into prod)
}

var restoreModes = []string{api.RestoreNewHost, api.RestoreInPlace, api.RestorePartial, api.RestoreRename}

// webRules answers every case of the web's job types for o, keyed "type|env|mode|source env".
// mode and source env are empty except for restore (mode, source) and restore_test (source).
func webRules(o operator) string {
	out := map[string]webRule{}
	add := func(typ string, env api.Env, mode string, src api.Env) {
		var p json.RawMessage
		if src != "" {
			p, _ = json.Marshal(map[string]string{"mode": mode, "source_env": string(src)})
		}
		req, err := policy.ForJob(typ, env, p)
		r := webRule{Role: req.MinRole, Confirm: req.NeedConfirm}
		switch {
		case errors.Is(err, policy.ErrForbidden):
			r.Err = "prod에는 다른 env의 데이터를 DB복구할 수 없습니다"
		case err != nil:
			r.Err = err.Error()
		default:
			r.OK = o.can(env, req.MinRole)
		}
		out[typ+"|"+string(env)+"|"+mode+"|"+string(src)] = r
	}
	for _, env := range allEnvs {
		for t := range webScheduleTypes { // the schedule form offers package jobs too
			switch t {
			case policy.JobRestore:
				for _, m := range restoreModes {
					for _, src := range allEnvs {
						add(t, env, m, src)
					}
				}
			case policy.JobRestoreTest:
				for _, src := range allEnvs {
					add(t, env, "", src)
				}
			default:
				add(t, env, "", "")
			}
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}
