package mssql

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/secfile"
)

// Rotator changes the passwords of the agent's SQL logins (credential_rotate,
// docs/credential-rotate.md 4.3) with ALTER LOGIN as dba_agent.
type Rotator struct{ X Exporter }

func (r Rotator) Managed() bool               { return r.X.Managed() }
func (Rotator) Accounts() []string            { return []string{ExporterLogin, Login} }
func (Rotator) SecretName(acct string) string { return SecretName(acct) }
func (Rotator) NewPassword() (string, error)  { return password() }

func (r Rotator) addr() (string, error) {
	if r.X.Server != "" {
		return r.X.Server, nil
	}
	a, err := ReadAccount(r.X.Secrets)
	return a.Server, err
}

var dsnRe = regexp.MustCompile(`(?m)^\s*data_source_name:\s*'(.*)'\s*$`)

func (r Rotator) Current(_ context.Context, acct string) (string, error) {
	switch acct {
	case Login:
		a, err := ReadAccount(r.X.Secrets)
		return a.Password, err
	case ExporterLogin:
		b, err := os.ReadFile(r.X.config())
		if err != nil {
			return "", err
		}
		m := dsnRe.FindSubmatch(b)
		if m == nil {
			return "", errors.New(r.X.config() + ": no data_source_name")
		}
		u, err := url.Parse(strings.ReplaceAll(string(m[1]), "''", "'"))
		if err != nil {
			return "", errors.New(r.X.config() + ": data_source_name does not parse")
		}
		pw, _ := u.User.Password()
		return pw, nil
	}
	return "", fmt.Errorf("unknown login %s", acct)
}

func (r Rotator) Check(ctx context.Context, acct, pw string) error {
	addr, err := r.addr()
	if err != nil {
		return err
	}
	db, err := open(ctx, DSN(addr, acct, pw, ""))
	if err != nil {
		return redact(err, pw)
	}
	return db.Close()
}

func (r Rotator) Apply(ctx context.Context, acct, old, pw string) error {
	addr, err := r.addr()
	if err != nil {
		return err
	}
	a, err := ReadAccount(r.X.Secrets)
	if err != nil {
		return err
	}
	as := a.Password
	if acct == Login && as != old {
		as = old // putting dba_agent's password back: the database has the new one
	}
	db, err := open(ctx, DSN(addr, Login, as, ""))
	if err != nil {
		return redact(redact(err, old), pw)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "ALTER LOGIN "+quoteName(acct)+" WITH PASSWORD = "+quoteString(pw)); err != nil {
		return fmt.Errorf("ALTER LOGIN %s: %w", acct, redact(redact(err, old), pw))
	}
	return nil
}

func (Rotator) Finish(context.Context, string) error { return nil }

func (r Rotator) Store(ctx context.Context, acct, pw string) (func(context.Context) error, error) {
	switch acct {
	case Login:
		a, err := ReadAccount(r.X.Secrets)
		if err != nil {
			// the file also holds the server address: it cannot be made from the escrow alone
			return nil, fmt.Errorf("%s: %v (run mssql_adopt again if it is gone)", r.X.Secrets, err)
		}
		prev := a
		undo := func(context.Context) error { return WriteAccount(r.X.Secrets, prev) }
		a.Password = pw
		return undo, WriteAccount(r.X.Secrets, a)
	case ExporterLogin:
		path := r.X.config()
		prev, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		restart := func(ctx context.Context) error {
			if r.X.Sys == nil {
				return nil
			}
			return r.X.Sys.Control(ctx, "restart", ExporterService)
		}
		undo := func(ctx context.Context) error {
			if err := secfile.WriteFile(path, prev); err != nil {
				return err
			}
			return restart(ctx)
		}
		addr, err := r.addr()
		if err != nil {
			return nil, err
		}
		if err := secfile.WriteFile(path, []byte(ExporterConfig(addr, pw))); err != nil {
			return undo, err
		}
		if err := restart(ctx); err != nil {
			return undo, err
		}
		if r.X.Sys != nil {
			if err := r.X.ProbeExporterUp(ctx, 30*time.Second); err != nil {
				return undo, fmt.Errorf("sql_exporter after the restart: %w", err)
			}
		}
		return undo, nil
	}
	return nil, fmt.Errorf("unknown login %s", acct)
}
