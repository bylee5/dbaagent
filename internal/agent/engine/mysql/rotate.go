package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/bylee5/dbaagent/internal/mycnf"
)

// Rotator changes the passwords of the agent's MySQL accounts (credential_rotate,
// docs/credential-rotate.md 4.1). The new password is added with RETAIN CURRENT PASSWORD so
// the old one keeps working until the local files hold the new one; Finish discards it. The
// change stays on this server: sql_log_bin is off for the statement.
type Rotator struct{ *Engine }

func (r Rotator) Managed() bool               { return r.managed() }
func (Rotator) Accounts() []string            { return []string{userExporter, userRoot, userAgent} }
func (Rotator) SecretName(acct string) string { return SecretName(acct) }

// file is the local file holding an account's password ("" for root: it has none).
func (r Rotator) file(acct string) string {
	switch acct {
	case userAgent:
		return r.Paths.Secrets
	case userExporter:
		return r.Paths.ExporterCnf
	}
	return ""
}

func (r Rotator) Current(_ context.Context, acct string) (string, error) {
	f := r.file(acct)
	if f == "" {
		return "", nil
	}
	c, err := mycnf.Load(f)
	if err != nil {
		return "", err
	}
	return c.Password, nil
}

// socket is the server socket: from the agent's file, or from my.cnf when that file is gone
// (secret_restore writes it back).
func (r Rotator) socket() (string, error) {
	c, err := loadClient(r.Paths.Secrets)
	if err == nil && c.Socket != "" {
		return c.Socket, nil
	}
	opts, oerr := r.serverOptions()
	if oerr != nil {
		if err != nil {
			return "", err
		}
		return "", oerr
	}
	return opts["socket"], nil
}

func (r Rotator) Check(ctx context.Context, acct, pw string) error {
	sock, err := r.socket()
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", mycnf.Client{User: acct, Password: pw, Socket: sock}.DSN(""))
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("%s", redact(err.Error(), pw))
	}
	return nil
}

// admin runs statements as dba_agent with the password its file holds.
func (r Rotator) admin(ctx context.Context, stmts string, secrets ...string) error {
	c, err := loadClient(r.Paths.Secrets)
	if err != nil {
		return err
	}
	if _, err := r.cli(ctx, c.User, c.Password, c.Socket, []string{"--batch"}, stmts); err != nil {
		return fmt.Errorf("%s", redact(err.Error(), secrets...))
	}
	return nil
}

func (r Rotator) Apply(ctx context.Context, acct, old, pw string) error {
	// dba_agent changes its own password too: its file still holds the old one, which the
	// server keeps taking as the secondary password until Finish
	return r.admin(ctx, fmt.Sprintf("SET sql_log_bin = 0;\nALTER USER '%s'@'localhost' IDENTIFIED BY '%s' RETAIN CURRENT PASSWORD;\n", acct, pw), old, pw)
}

func (r Rotator) Finish(ctx context.Context, acct string) error {
	return r.admin(ctx, fmt.Sprintf("SET sql_log_bin = 0;\nALTER USER '%s'@'localhost' DISCARD OLD PASSWORD;\n", acct))
}

func (r Rotator) Store(ctx context.Context, acct, pw string) (func(context.Context) error, error) {
	f := r.file(acct)
	if f == "" {
		return func(context.Context) error { return nil }, nil
	}
	prev, err := os.ReadFile(f)
	missing := errors.Is(err, fs.ErrNotExist) && acct == userAgent // the agent's own file: made again
	if err != nil && !missing {
		return nil, err
	}
	sock, err := r.socket()
	if err != nil {
		return nil, err
	}
	var write func(string) error
	if acct == userAgent {
		write = func(s string) error { return writePrivate(f, s) }
	} else {
		write = func(s string) error { return writeKeepingOwner(f, s) }
	}
	undo := func(ctx context.Context) error {
		if missing {
			return os.Remove(f)
		}
		if err := write(string(prev)); err != nil {
			return err
		}
		if acct == userExporter {
			return r.Sys.Control(ctx, "restart", ExporterUnit)
		}
		return nil
	}
	if err := write(clientFile(acct, pw, sock)); err != nil {
		return undo, err
	}
	if acct == userExporter {
		if err := r.Sys.Control(ctx, "restart", ExporterUnit); err != nil {
			return undo, err
		}
		if err := r.probeExporter(ctx, 30*time.Second); err != nil {
			return undo, fmt.Errorf("mysqld_exporter after the restart: %w", err)
		}
	}
	return undo, nil
}
