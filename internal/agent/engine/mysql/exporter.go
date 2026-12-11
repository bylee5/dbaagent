package mysql

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// SetupExporter points a freshly installed mysqld_exporter at the server: its account file
// gets the escrowed password of the exporter account the engine install created, and the
// unit is enabled and restarted (exporter_install, docs/server-edit.md 6).
func (e *Engine) SetupExporter(ctx context.Context) error {
	if !e.managed() {
		return errors.New("MySQL is not installed by the agent here: its install job sets up mysqld_exporter")
	}
	c, err := loadClient(e.Paths.Secrets)
	if err != nil {
		return err
	}
	sv, err := e.Escrow.GetSecret(ctx, SecretName(userExporter), 0)
	if err != nil {
		return fmt.Errorf("escrowed password of %s: %w", userExporter, err)
	}
	if err := writeKeepingOwner(e.Paths.ExporterCnf, clientFile(userExporter, sv.Value, c.Socket)); err != nil {
		return err
	}
	if err := e.Sys.EnableNow(ctx, ExporterUnit); err != nil {
		return err
	}
	return e.Sys.Control(ctx, "restart", ExporterUnit) // re-read the account file
}

// ProbeExporterUp waits until mysqld_exporter reports mysql_up 1.
func (e *Engine) ProbeExporterUp(ctx context.Context, within time.Duration) error {
	return e.probeExporter(ctx, within)
}
