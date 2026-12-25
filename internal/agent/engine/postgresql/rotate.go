package postgresql

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Rotator changes the passwords of the agent's PostgreSQL roles (credential_rotate,
// docs/postgresql.md 9). ALTER ROLE runs as the postgres role over peer authentication, so a
// half-done change of dba_agent's own password never locks the agent out, and the password
// goes in as a SCRAM verifier (PG3).
type Rotator struct{ *Engine }

func (r Rotator) Managed() bool               { return r.Engine.Managed() }
func (Rotator) Accounts() []string            { return []string{userExporter, userAgent} }
func (Rotator) SecretName(acct string) string { return SecretName(acct) }

func (r Rotator) Current(_ context.Context, acct string) (string, error) {
	switch acct {
	case userAgent:
		c, err := readPGPass(r.Paths.Secrets)
		return c.Password, err
	case userExporter:
		b, err := os.ReadFile(r.Paths.ExporterEnv)
		if err != nil {
			return "", err
		}
		return DSNPassword(string(b))
	}
	return "", fmt.Errorf("unknown account %s", acct)
}

// Check logs in as acct with pw over TCP, with the password in a temporary 0600 file.
func (r Rotator) Check(ctx context.Context, acct, pw string) error {
	port, err := r.port()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(r.TmpDir, "pgpass-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(pgpassLine("*", "*", acct, pw)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin("psql"), "-X", "-q", "-At", "-w", "-d", "postgres", "-c", "SELECT 1")
	env := r.env(port)
	for i, v := range env {
		switch {
		case strings.HasPrefix(v, "PGPASSFILE="):
			env[i] = "PGPASSFILE=" + f.Name()
		case strings.HasPrefix(v, "PGUSER="):
			env[i] = "PGUSER=" + acct
		}
	}
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("login as %s: %v: %s", acct, err, redact(strings.TrimSpace(string(out)), pw))
	}
	return nil
}

func (r Rotator) Apply(ctx context.Context, acct, old, pw string) error {
	opts, err := r.Settings()
	if err != nil {
		return err
	}
	v, err := ScramVerifier(pw)
	if err != nil {
		return err
	}
	if _, err := r.asPostgres(ctx, opts, fmt.Sprintf("SET log_statement = 'none';\nALTER ROLE %s PASSWORD %s;\n", ident(acct), literal(v))); err != nil {
		return fmt.Errorf("%s", redact(err.Error(), old, pw))
	}
	return nil
}

// Finish has nothing to do: PostgreSQL keeps one password per role.
func (Rotator) Finish(context.Context, string) error { return nil }

func (r Rotator) Store(ctx context.Context, acct, pw string) (func(context.Context) error, error) {
	port, err := r.port()
	if err != nil {
		return nil, err
	}
	if acct == userAgent {
		prev, err := os.ReadFile(r.Paths.Secrets)
		missing := errors.Is(err, fs.ErrNotExist) // the agent's own file: secret_restore makes it again
		if err != nil && !missing {
			return nil, err
		}
		undo := func(context.Context) error {
			if missing {
				return os.Remove(r.Paths.Secrets)
			}
			return writePrivate(r.Paths.Secrets, string(prev))
		}
		return undo, writePrivate(r.Paths.Secrets, pgpassLine(hostOr(r.Paths.Host), port, userAgent, pw))
	}
	prev, err := os.ReadFile(r.Paths.ExporterEnv)
	if err != nil {
		return nil, err
	}
	undo := func(ctx context.Context) error {
		if err := writeKeepingOwner(r.Paths.ExporterEnv, string(prev)); err != nil {
			return err
		}
		if r.Sys == nil {
			return nil
		}
		return r.Sys.Control(ctx, "restart", ExporterUnit)
	}
	if err := r.writeExporter(ctx, port, pw); err != nil {
		return undo, err
	}
	if r.Sys != nil {
		if err := r.probeExporter(ctx, 30*time.Second); err != nil {
			return undo, fmt.Errorf("postgres_exporter after the restart: %w", err)
		}
	}
	return undo, nil
}
