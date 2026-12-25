package credrotate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Restore is the secret_restore job (docs/credential-reset.md 2): it writes the latest
// escrow value of each account back to the local files, when the files were lost or hold a
// wrong value. The database is not changed: the escrow value must already log in.
type Restore struct {
	Engines map[string]Rotator
	Escrow  Escrow
	Locks   map[string]*sync.Mutex
}

// RestoreAccount is one account in the secret_restore result.
type RestoreAccount struct {
	Account string `json:"account"`
	Secret  string `json:"secret"`
	Version int    `json:"version,omitempty"` // escrow version written or found
	// State is restored (written), same (the file already held it), skipped (no local file
	// for this account, or its exporter is not installed) or failed.
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// RestoreResult is the secret_restore result: no passwords.
type RestoreResult struct {
	Engine   string           `json:"engine"`
	Accounts []RestoreAccount `json:"accounts"`
}

func (h Restore) handler() Handler {
	return Handler{Engines: h.Engines, Escrow: h.Escrow, Locks: h.Locks}
}

// Precheck: the escrow holds at least one of the accounts. The engine's Managed() is not
// asked: it looks at the local file the job is about to write.
func (h Restore) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, r, accts, err := h.handler().parse(j)
	if err != nil {
		return err
	}
	for _, a := range accts {
		if _, err := h.Escrow.GetSecret(ctx, r.SecretName(a), 0); err == nil {
			prog(fmt.Sprintf("%s: escrow holds %s", p.Engine, r.SecretName(a)), 0.05)
			return nil
		}
	}
	return fmt.Errorf("%s: the escrow holds none of %s (see docs/credential-reset.md 3: credential_reset)", p.Engine, strings.Join(accts, ", "))
}

func (h Restore) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, r, accts, err := h.handler().parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.handler().lock(ctx, p.Engine)
	if err != nil {
		return nil, err
	}
	defer unlock()
	res := RestoreResult{Engine: p.Engine}
	var failed []string
	n := 0
	for i, a := range accts {
		prog("restoring "+a, 0.1+0.8*float64(i)/float64(len(accts)))
		out := h.restore(ctx, r, a)
		res.Accounts = append(res.Accounts, out)
		switch out.State {
		case "failed":
			failed = append(failed, a+": "+out.Error)
		case "restored":
			n++
		}
	}
	b, _ := json.Marshal(res)
	if len(failed) > 0 {
		return b, errors.New(strings.Join(failed, "; "))
	}
	prog(fmt.Sprintf("%d local files written from the escrow", n), 0.95)
	return b, nil
}

// restore writes one account's escrow value back (2.2).
func (h Restore) restore(ctx context.Context, r Rotator, a string) RestoreAccount {
	out := RestoreAccount{Account: a, Secret: r.SecretName(a)}
	fail := func(msg string) RestoreAccount {
		out.State, out.Error = "failed", msg
		return out
	}
	s, err := h.Escrow.GetSecret(ctx, out.Secret, 0)
	if err != nil {
		return fail("no escrow value (credential_reset, docs/credential-reset.md 3): " + err.Error())
	}
	out.Version = s.Version
	cur, curErr := r.Current(ctx, a)
	if curErr == nil && cur == "" {
		out.State = "skipped" // the account keeps no local file (MySQL root)
		return out
	}
	if err := r.Check(ctx, a, s.Value); err != nil {
		return fail(fmt.Sprintf("escrow version %d does not log in, nothing was written (credential_reset, docs/credential-reset.md 3): %s",
			s.Version, redact(err.Error(), s.Value, cur)))
	}
	if curErr == nil && cur == s.Value {
		out.State = "same"
		return out
	}
	undo, err := r.Store(ctx, a, s.Value)
	if errors.Is(err, fs.ErrNotExist) {
		out.State = "skipped" // a package file that is not there: the exporter is not installed
		return out
	}
	if err == nil {
		err = r.Check(ctx, a, s.Value)
	}
	if err != nil {
		msg := "writing the local files: " + redact(err.Error(), s.Value, cur)
		if undo != nil {
			if uerr := undo(ctx); uerr != nil {
				msg += "; putting the files back: " + redact(uerr.Error(), s.Value, cur)
			}
		}
		return fail(msg)
	}
	out.State = "restored"
	return out
}

func (h Restore) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
