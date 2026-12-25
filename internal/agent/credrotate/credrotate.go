// Package credrotate is the credential_rotate job (docs/credential-rotate.md): it gives the
// database accounts the agent made new random passwords. For each account: escrow first, then
// the database, then the local files, then a check; on a failure the old password is put back
// and escrowed again as a new version, so the latest escrow version always matches the
// database when the job ends (3.2). The job survives an agent restart (3.3).
package credrotate

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Rotator changes the passwords of one engine's accounts.
type Rotator interface {
	// Managed is true when the agent manages this engine on the host.
	Managed() bool
	// Accounts are the accounts that can be rotated, in the order they are rotated.
	Accounts() []string
	// SecretName is the escrow name of an account (e.g. mysql.dba_agent).
	SecretName(account string) string
	// Current is the password in use: from the local file, or "" when the account has
	// none (MySQL root) and the escrow holds it.
	Current(ctx context.Context, account string) (string, error)
	// Check logs in as the account with pw.
	Check(ctx context.Context, account, pw string) error
	// Apply sets pw in the database; old may stay valid until Finish (MySQL dual passwords).
	Apply(ctx context.Context, account, old, pw string) error
	// Store writes pw to the local files that hold it and restarts what reads them; the
	// returned func puts the files back.
	Store(ctx context.Context, account, pw string) (undo func(context.Context) error, err error)
	// Finish ends the change (MySQL: DISCARD OLD PASSWORD).
	Finish(ctx context.Context, account string) error
}

// Escrow stores secrets on the controller (*client.Client).
type Escrow interface {
	PutSecret(ctx context.Context, name, value string) (int, error)
	GetSecret(ctx context.Context, name string, version int) (api.SecretValue, error)
}

// Handler is the credential_rotate job.
type Handler struct {
	Engines map[string]Rotator
	Escrow  Escrow
	// Locks are the instance locks (DESIGN 5.2) by engine.
	Locks map[string]*sync.Mutex
	// Password makes a new password; nil uses 32 letters and digits.
	Password func() (string, error)
}

// Params are the job's params.
type Params struct {
	Engine   string   `json:"engine"`
	Accounts []string `json:"accounts,omitempty"`
}

// Account is one account in the result.
type Account struct {
	Account string `json:"account"`
	Secret  string `json:"secret"`
	From    int    `json:"from,omitempty"` // escrow version before
	To      int    `json:"to,omitempty"`   // escrow version that matches the database now
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// Result is the job's result: no passwords, only escrow versions.
type Result struct {
	Engine   string    `json:"engine"`
	Accounts []Account `json:"accounts"`
}

// state is the checkpoint: the account being rotated and its escrow versions.
type state struct {
	Done    []Account `json:"done,omitempty"`
	Account string    `json:"account,omitempty"`
	Old     int       `json:"old,omitempty"` // escrow version of the old password
	New     int       `json:"new,omitempty"` // escrow version of the new one
}

func (h Handler) parse(j api.Job) (Params, Rotator, []string, error) {
	var p Params
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, nil, nil, fmt.Errorf("params: %w", err)
		}
	}
	r, ok := h.Engines[p.Engine]
	if !ok || r == nil {
		return p, nil, nil, fmt.Errorf("engine %q: not supported here", p.Engine)
	}
	all := r.Accounts()
	accts := p.Accounts
	if len(accts) == 0 {
		accts = all
	}
	for _, a := range accts {
		if !slices.Contains(all, a) {
			return p, nil, nil, fmt.Errorf("account %q cannot be rotated (%s: %s)", a, p.Engine, strings.Join(all, ", "))
		}
	}
	// keep the engine's order: the agent's own account is not first by accident
	var ordered []string
	for _, a := range all {
		if slices.Contains(accts, a) {
			ordered = append(ordered, a)
		}
	}
	return p, r, ordered, nil
}

// present drops, when the job named no accounts, those whose local file does not exist: an
// exporter that was never installed has nothing to rotate.
func present(ctx context.Context, p Params, r Rotator, accts []string) []string {
	if len(p.Accounts) > 0 {
		return accts
	}
	var out []string
	for _, a := range accts {
		if _, err := r.Current(ctx, a); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// Precheck: the engine is managed and every account logs in with the password in use.
func (h Handler) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, r, accts, err := h.parse(j)
	if err != nil {
		return err
	}
	if !r.Managed() {
		return fmt.Errorf("%s is not managed by the agent on this host", p.Engine)
	}
	if accts = present(ctx, p, r, accts); len(accts) == 0 {
		return fmt.Errorf("%s: no account to rotate here", p.Engine)
	}
	for _, a := range accts {
		if _, _, err := h.current(ctx, r, a); err != nil {
			return err
		}
	}
	prog(fmt.Sprintf("%d accounts log in: %s", len(accts), strings.Join(accts, ", ")), 0.05)
	return nil
}

// current returns the password in use and its escrow version (0 when the escrow does not
// hold the same value: it is escrowed again before the change).
func (h Handler) current(ctx context.Context, r Rotator, a string) (string, int, error) {
	pw, err := r.Current(ctx, a)
	if err != nil {
		return "", 0, fmt.Errorf("%s: reading the password in use: %w", a, err)
	}
	ver := 0
	if s, err := h.Escrow.GetSecret(ctx, r.SecretName(a), 0); err == nil {
		if pw == "" {
			pw = s.Value
		}
		if s.Value == pw {
			ver = s.Version
		}
	} else if pw == "" {
		return "", 0, fmt.Errorf("%s: no local file and no escrow (%s): %w", a, r.SecretName(a), err)
	}
	if err := r.Check(ctx, a, pw); err != nil {
		return "", 0, fmt.Errorf("%s: the password in use does not log in (see dbactl secret get, DESIGN 3.5.3): %w", a, err)
	}
	return pw, ver, nil
}

func (h Handler) lock(ctx context.Context, engine string) (func(), error) {
	m := h.Locks[engine]
	if m == nil {
		return func() {}, nil
	}
	for !m.TryLock() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the instance lock: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
	return m.Unlock, nil
}

func (h Handler) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	return h.run(ctx, j, state{}, prog)
}

// Resume continues after an agent restart: an account half way through is finished with the
// password the database takes (3.3).
func (h Handler) Resume(ctx context.Context, j api.Job, raw json.RawMessage, prog jobrunner.Progress) (json.RawMessage, error) {
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	return h.run(ctx, j, st, prog)
}

func (h Handler) run(ctx context.Context, j api.Job, st state, prog jobrunner.Progress) (json.RawMessage, error) {
	p, r, accts, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx, p.Engine)
	if err != nil {
		return nil, err
	}
	defer unlock()
	accts = present(ctx, p, r, accts)
	res := Result{Engine: p.Engine, Accounts: st.Done}
	var failed []string
	for i, a := range accts {
		if slices.ContainsFunc(st.Done, func(d Account) bool { return d.Account == a }) {
			continue
		}
		prog("rotating "+a, 0.1+0.8*float64(i)/float64(len(accts)))
		var out Account
		if st.Account == a {
			out = h.resume(ctx, r, a, st)
		} else {
			out = h.rotate(ctx, r, a, st.Done)
		}
		res.Accounts = append(res.Accounts, out)
		st = state{Done: res.Accounts}
		_ = jobrunner.Checkpoint(ctx, st)
		if !out.OK {
			failed = append(failed, a+": "+out.Error)
		}
	}
	b, _ := json.Marshal(res)
	if len(failed) > 0 {
		return b, errors.New(strings.Join(failed, "; "))
	}
	prog(fmt.Sprintf("%d accounts have new passwords", len(res.Accounts)), 0.95)
	return b, nil
}

// rotate changes one account (3.2).
func (h Handler) rotate(ctx context.Context, r Rotator, a string, done []Account) Account {
	out := Account{Account: a, Secret: r.SecretName(a)}
	old, oldVer, err := h.current(ctx, r, a)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if oldVer == 0 { // the escrow lags the database: escrow what is in use first
		if oldVer, err = h.Escrow.PutSecret(ctx, out.Secret, old); err != nil {
			out.Error = "escrow of the password in use: " + err.Error()
			return out
		}
	}
	out.From = oldVer
	gen := h.Password
	if g, ok := r.(interface{ NewPassword() (string, error) }); ok && gen == nil {
		gen = g.NewPassword // the engine's own rules (MSSQL CHECK_POLICY)
	}
	if gen == nil {
		gen = NewPassword
	}
	pw, err := gen()
	if err != nil {
		out.Error = err.Error()
		return out
	}
	newVer, err := h.Escrow.PutSecret(ctx, out.Secret, pw)
	if err != nil {
		out.Error = "escrow (nothing was changed): " + err.Error()
		out.To = oldVer
		return out
	}
	_ = jobrunner.Checkpoint(ctx, state{Done: done, Account: a, Old: oldVer, New: newVer})
	if err := r.Apply(ctx, a, old, pw); err != nil {
		return h.giveUp(ctx, r, out, old, "changing it in the database", err, nil, false, pw)
	}
	return h.finish(ctx, r, out, old, pw, newVer)
}

// finish stores and checks the new password; on a failure the old one comes back.
func (h Handler) finish(ctx context.Context, r Rotator, out Account, old, pw string, newVer int) Account {
	undo, err := r.Store(ctx, out.Account, pw)
	if err != nil {
		return h.giveUp(ctx, r, out, old, "writing the local files", err, undo, true, pw)
	}
	if err := r.Check(ctx, out.Account, pw); err != nil {
		return h.giveUp(ctx, r, out, old, "logging in with the new password", err, undo, true, pw)
	}
	if err := r.Finish(ctx, out.Account); err != nil {
		out.Error = "warning: " + redact(err.Error(), old, pw) // the new password works; the old one lives on
	}
	out.OK, out.To = true, newVer
	return out
}

// giveUp puts the old password back where the new one went and escrows it again, so the
// latest escrow version matches the database (2.1).
func (h Handler) giveUp(ctx context.Context, r Rotator, out Account, old, step string, cause error,
	undo func(context.Context) error, applied bool, pw string) Account {
	msg := step + ": " + redact(cause.Error(), old, pw)
	if undo != nil {
		if err := undo(ctx); err != nil {
			msg += "; putting the files back: " + redact(err.Error(), old, pw)
		}
	}
	if applied {
		if err := r.Apply(ctx, out.Account, pw, old); err != nil {
			out.Error = msg + "; putting the old password back failed: " + redact(err.Error(), old, pw) +
				" (the database has escrow version of the new password; see DESIGN 3.5.3)"
			return out
		}
		_ = r.Finish(ctx, out.Account)
	}
	v, err := h.Escrow.PutSecret(ctx, out.Secret, old)
	if err != nil {
		out.Error = msg + "; escrow of the old password again failed: " + err.Error() +
			fmt.Sprintf(" (the database has the password of escrow version %d)", out.From)
		out.To = out.From
		return out
	}
	out.To = v
	out.Error = msg + "; the old password is back"
	return out
}

// resume finishes an account the last agent process left half way (3.3).
func (h Handler) resume(ctx context.Context, r Rotator, a string, st state) Account {
	out := Account{Account: a, Secret: r.SecretName(a), From: st.Old}
	get := func(v int) string {
		s, err := h.Escrow.GetSecret(ctx, out.Secret, v)
		if err != nil {
			return ""
		}
		return s.Value
	}
	old, pw := get(st.Old), get(st.New)
	if old == "" || pw == "" {
		out.Error = fmt.Sprintf("escrow versions %d and %d of %s could not be read", st.Old, st.New, out.Secret)
		return out
	}
	switch {
	case r.Check(ctx, a, pw) == nil:
		return h.finish(ctx, r, out, old, pw, st.New)
	case r.Check(ctx, a, old) == nil:
		if err := r.Apply(ctx, a, old, pw); err != nil {
			return h.giveUp(ctx, r, out, old, "changing it in the database", err, nil, false, pw)
		}
		return h.finish(ctx, r, out, old, pw, st.New)
	default:
		out.Error = fmt.Sprintf("neither escrow version %d nor %d of %s logs in (DESIGN 3.5.3)", st.Old, st.New, out.Secret)
		return out
	}
}

func (h Handler) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// NewPassword is 32 letters and digits without look-alikes: every engine takes them in a
// quoted literal and in a URL without escaping.
func NewPassword() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b), nil
}

func redact(s string, secrets ...string) string {
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "***")
		}
	}
	return s
}
