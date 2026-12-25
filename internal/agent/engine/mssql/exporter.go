package mssql

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/secfile"
	"github.com/bylee5/dbaagent/internal/agent/winpkg"
)

// ExporterLogin is the SQL login sql_exporter connects with (docs/windows-mssql.md 4.2): it
// reads server state and metadata, nothing else.
const ExporterLogin = "dba_exporter"

// ExporterService is sql_exporter's Windows service.
const ExporterService = "sql_exporter"

// Services starts and restarts Windows services (winpkg.Services).
type Services interface {
	EnableNow(ctx context.Context, unit string) error
	Control(ctx context.Context, action, unit string) error
}

// Exporter points sql_exporter at the instance (exporter_install): it gives the exporter login
// a new password (escrowed first), grants it what the standard collector reads, writes
// sql_exporter.yml readable by SYSTEM and Administrators only, and (re)starts the service.
type Exporter struct {
	*Engine
	Sys Services
	// Config is sql_exporter.yml (winpkg.SQLExporterConfig when empty).
	Config string
	// MetricsURL is where ProbeExporterUp reads (http://127.0.0.1:9399/metrics when empty).
	MetricsURL string
}

func (x Exporter) config() string {
	if x.Config != "" {
		return x.Config
	}
	return winpkg.SQLExporterConfig
}

func (x Exporter) SetupExporter(ctx context.Context) error {
	if !x.Managed() {
		return errors.New("SQL Server is not adopted yet: run mssql_adopt first")
	}
	if x.Lock != nil {
		x.Lock.Lock()
		defer x.Lock.Unlock()
	}
	f, err := x.Pick()
	if err != nil {
		return err
	}
	addr, err := x.Address(f)
	if err != nil {
		return err
	}
	db, err := x.Open(ctx, "")
	if err != nil {
		return err
	}
	defer db.Close()
	pw, err := password()
	if err != nil {
		return err
	}
	if _, err := x.Escrow.PutSecret(ctx, SecretName(ExporterLogin), pw); err != nil {
		return fmt.Errorf("escrow: %w", err)
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.server_principals WHERE name = @p1 AND type = 'S'`, ExporterLogin).Scan(&exists); err != nil {
		return err
	}
	stmt := "CREATE LOGIN " + quoteName(ExporterLogin) + " WITH PASSWORD = " + quoteString(pw) +
		", CHECK_POLICY = OFF, CHECK_EXPIRATION = OFF, DEFAULT_DATABASE = [master]"
	if exists > 0 {
		stmt = "ALTER LOGIN " + quoteName(ExporterLogin) + " WITH PASSWORD = " + quoteString(pw) +
			", CHECK_POLICY = OFF, CHECK_EXPIRATION = OFF; ALTER LOGIN " + quoteName(ExporterLogin) + " ENABLE"
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("%s login: %w", ExporterLogin, redact(err, pw))
	}
	for _, perm := range []string{"VIEW SERVER STATE", "VIEW ANY DEFINITION", "CONNECT ANY DATABASE"} {
		if _, err := db.ExecContext(ctx, "GRANT "+perm+" TO "+quoteName(ExporterLogin)); err != nil {
			return fmt.Errorf("GRANT %s: %w", perm, err)
		}
	}
	if err := secfile.WriteFile(x.config(), []byte(ExporterConfig(addr, pw))); err != nil {
		return err
	}
	if x.Sys == nil {
		return nil
	}
	if err := x.Sys.EnableNow(ctx, ExporterService); err != nil {
		return err
	}
	return x.Sys.Control(ctx, "restart", ExporterService) // re-read the configuration
}

// ExporterConfig is sql_exporter.yml for the instance at addr.
func ExporterConfig(addr, pw string) string {
	dsn := strings.Replace(DSN(addr, ExporterLogin, pw, ""), "app+name=dba-agent", "app+name=sql_exporter", 1)
	return `# written by dba-agent (exporter_install); the next exporter_install rewrites it
global:
  scrape_timeout: 10s
  scrape_timeout_offset: 500ms
  min_interval: 0s
  max_connections: 3
  max_idle_connections: 3
target:
  data_source_name: '` + strings.ReplaceAll(dsn, "'", "''") + `'
  collectors: [mssql_standard]
collector_files:
  - "*.collector.yml"
`
}

// ProbeExporterUp waits until sql_exporter answers with the instance's metrics.
func (x Exporter) ProbeExporterUp(ctx context.Context, within time.Duration) error {
	u := x.MetricsURL
	if u == "" {
		u = "http://127.0.0.1:9399/metrics"
	}
	deadline := time.Now().Add(within)
	var last error
	for {
		last = probeMetrics(ctx, u)
		if last == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func probeMetrics(ctx context.Context, u string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	if !strings.Contains(string(b), "\nmssql_") && !strings.HasPrefix(string(b), "mssql_") {
		return fmt.Errorf("%s answers without SQL Server metrics: is the login able to connect?", u)
	}
	return nil
}
