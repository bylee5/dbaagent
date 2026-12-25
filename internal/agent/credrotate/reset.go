package credrotate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Resetter sets passwords without knowing the current ones (credential_reset,
// docs/credential-reset.md 3).
type Resetter interface {
	Rotator
	// Installed reports whether the server is on the host (Managed looks at the agent's
	// secret file, which may be the thing that was lost).
	Installed(ctx context.Context) bool
	// Reset sets each account's password; the server may be restarted without
	// authentication meanwhile. The map holds the accounts that failed on their own (one the
	// database does not have); the error is for the whole reset.
	Reset(ctx context.Context, pws map[string]string, prog func(string)) (map[string]error, error)
	// Recover brings the server back to normal: after an agent restart cut a Reset short.
	Recover(ctx context.Context) error
}

// Reset is the credential_reset job.
type Reset struct {
	Engines map[string]Rotator
	Escrow  Escrow
	Locks   map[string]*sync.Mutex
	// Password makes a new password; nil uses the engine's rules or NewPassword.
	Password func() (string, error)
}

// resetState is the checkpoint: db while the server may run without authentication, files
// once the database has the new passwords.
type resetState struct {
	Stage    string         `json:"stage"`
	Versions map[string]int `json:"versions,omitempty"`
}

func (h Reset) handler() Handler {
	return Handler{Engines: h.Engines, Escrow: h.Escrow, Locks: h.Locks, Password: h.Password}
}

func (h Reset) parse(j api.Job) (Params, Resetter, []string, error) {
	p, r, accts, err := h.handler().parse(j)
	if err != nil {
		return p, nil, nil, err
	}
	rs, ok := r.(Resetter)
	if !ok {
		return p, nil, nil, fmt.Errorf("credential_reset does not support %s (runbook, DESIGN 3.5.3)", p.Engine)
	}
	return p, rs, accts, nil
}

func (h Reset) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, r, accts, err := h.parse(j)
	if err != nil {
		return err
	}
	if !r.Installed(ctx) {
		return fmt.Errorf("no %s server on this host", p.Engine)
	}
	prog(fmt.Sprintf("%s: resetting %s", p.Engine, strings.Join(accts, ", ")), 0.05)
	return nil
}

func (h Reset) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, r, accts, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.handler().lock(ctx, p.Engine)
	if err != nil {
		return nil, err
	}
	defer unlock()
	gen := h.Password
	if g, ok := r.(interface{ NewPassword() (string, error) }); ok && gen == nil {
		gen = g.NewPassword
	}
	if gen == nil {
		gen = NewPassword
	}
	res := Result{Engine: p.Engine}
	idx := map[string]int{}
	pws, vers := map[string]string{}, map[string]int{}
	// 1. escrow first: nothing else changes when the controller cannot take them
	for _, a := range accts {
		pw, err := gen()
		if err != nil {
			return nil, err
		}
		v, err := h.Escrow.PutSecret(ctx, r.SecretName(a), pw)
		if err != nil {
			msg := "escrow: " + err.Error() + "; the database was not changed"
			if len(vers) > 0 {
				msg += fmt.Sprintf(" (escrow already has new versions for %s that the database does not have: run credential_reset again)", keys(vers))
			}
			return nil, errors.New(msg)
		}
		pws[a], vers[a] = pw, v
		idx[a] = len(res.Accounts)
		res.Accounts = append(res.Accounts, Account{Account: a, Secret: r.SecretName(a), To: v})
	}
	all := secretsOf(pws)
	_ = jobrunner.Checkpoint(ctx, resetState{Stage: "db", Versions: vers})
	// 2. the database
	prog("resetting the passwords in the database", 0.3)
	perAcct, err := r.Reset(ctx, pws, func(s string) { prog(s, 0.4) })
	if err != nil {
		b, _ := json.Marshal(res)
		return b, fmt.Errorf("reset: %s (escrow has new versions the database may not have: run credential_reset again)", redact(err.Error(), all...))
	}
	_ = jobrunner.Checkpoint(ctx, resetState{Stage: "files", Versions: vers})
	// 3. local files and a login with each new password
	var failed []string
	for i, a := range accts {
		prog("writing the local files of "+a, 0.6+0.3*float64(i)/float64(len(accts)))
		out := &res.Accounts[idx[a]]
		if e := perAcct[a]; e != nil {
			out.Error = redact(e.Error(), all...)
			failed = append(failed, a+": "+out.Error)
			continue
		}
		if _, err := r.Store(ctx, a, pws[a]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			out.Error = "writing the local files (run secret_restore): " + redact(err.Error(), all...)
			failed = append(failed, a+": "+out.Error)
			continue
		}
		if err := r.Check(ctx, a, pws[a]); err != nil {
			out.Error = "logging in with the new password: " + redact(err.Error(), all...)
			failed = append(failed, a+": "+out.Error)
			continue
		}
		out.OK = true
	}
	b, _ := json.Marshal(res)
	if len(failed) > 0 {
		return b, errors.New(strings.Join(failed, "; "))
	}
	prog(fmt.Sprintf("%d accounts have new passwords", len(accts)), 0.95)
	return b, nil
}

// Resume: an agent restart during the reset. The server is brought back to normal and the
// job fails; the operator runs it again (db) or runs secret_restore (files).
func (h Reset) Resume(ctx context.Context, j api.Job, raw json.RawMessage, _ jobrunner.Progress) (json.RawMessage, error) {
	var st resetState
	_ = json.Unmarshal(raw, &st)
	p, r, _, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	if st.Stage == "files" {
		return nil, fmt.Errorf("the agent restarted after the database had the new passwords: run secret_restore for %s", p.Engine)
	}
	if err := r.Recover(ctx); err != nil {
		return nil, fmt.Errorf("the agent restarted during the reset; bringing %s back failed: %w", p.Engine, err)
	}
	return nil, fmt.Errorf("the agent restarted during the reset; %s runs normally again: run credential_reset again", p.Engine)
}

func (h Reset) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

func keys(m map[string]int) string {
	var s []string
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return strings.Join(s, ", ")
}

func secretsOf(m map[string]string) []string {
	var s []string
	for _, v := range m {
		s = append(s, v)
	}
	return s
}
