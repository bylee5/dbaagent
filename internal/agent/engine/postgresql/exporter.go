package postgresql

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// exporterDSN is postgres_exporter's connection URI for dba_exporter.
func exporterDSN(port, pass string) string {
	u := url.URL{Scheme: "postgresql", User: url.UserPassword(userExporter, pass), Host: "127.0.0.1:" + port,
		Path: "/postgres", RawQuery: "sslmode=disable"}
	return u.String()
}

// SetDSN replaces DATA_SOURCE_NAME in the exporter's environment file and keeps the rest
// (comments, OPTIONS). A file without the line gets it appended.
func SetDSN(env, dsn string) string {
	line := `DATA_SOURCE_NAME="` + dsn + `"`
	lines := strings.Split(env, "\n")
	done := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "DATA_SOURCE_NAME=") {
			lines[i] = line
			done = true
		}
	}
	if !done {
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		lines = append(lines, line, "")
	}
	return strings.Join(lines, "\n")
}

// DSNPassword returns the password in the exporter environment's DATA_SOURCE_NAME.
func DSNPassword(env string) (string, error) {
	for _, l := range strings.Split(env, "\n") {
		v, ok := strings.CutPrefix(strings.TrimSpace(l), "DATA_SOURCE_NAME=")
		if !ok {
			continue
		}
		u, err := url.Parse(strings.Trim(v, `"'`))
		if err != nil {
			return "", fmt.Errorf("DATA_SOURCE_NAME: %w", err)
		}
		if u.User == nil {
			return "", errors.New("DATA_SOURCE_NAME has no user")
		}
		p, _ := u.User.Password()
		return p, nil
	}
	return "", errors.New("no DATA_SOURCE_NAME")
}

// writeExporter points the exporter at the server with pass and restarts it.
func (e *Engine) writeExporter(ctx context.Context, port, pass string) error {
	b, err := os.ReadFile(e.Paths.ExporterEnv)
	if err != nil {
		return err
	}
	if err := writeKeepingOwner(e.Paths.ExporterEnv, SetDSN(string(b), exporterDSN(port, pass))); err != nil {
		return err
	}
	if e.Sys == nil {
		return nil
	}
	if err := e.Sys.EnableNow(ctx, ExporterUnit); err != nil {
		return err
	}
	return e.Sys.Control(ctx, "restart", ExporterUnit) // re-read the environment file
}

// SetupExporter points a freshly installed postgres_exporter at the server with the escrowed
// password of dba_exporter (exporter_install, docs/server-edit.md 6).
func (e *Engine) SetupExporter(ctx context.Context) error {
	if !e.Managed() {
		return errors.New("PostgreSQL is not installed by the agent here: its install job sets up postgres_exporter")
	}
	port, err := e.port()
	if err != nil {
		return err
	}
	sv, err := e.Escrow.GetSecret(ctx, SecretName(userExporter), 0)
	if err != nil {
		return fmt.Errorf("escrowed password of %s: %w", userExporter, err)
	}
	return e.writeExporter(ctx, port, sv.Value)
}

// ProbeExporterUp waits until postgres_exporter reports pg_up 1.
func (e *Engine) ProbeExporterUp(ctx context.Context, within time.Duration) error {
	return e.probeExporter(ctx, within)
}
