package mongodb

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// SetupExporter points a freshly installed mongodb_exporter at the server with the escrowed
// password of the exporter account the engine install created, then enables and restarts it
// (exporter_install, docs/server-edit.md 6).
func (e *Engine) SetupExporter(ctx context.Context) error {
	if !e.Managed() {
		return errors.New("MongoDB is not installed by the agent here: its install job sets up mongodb_exporter")
	}
	c, err := e.conf()
	if err != nil {
		return err
	}
	sv, err := e.Escrow.GetSecret(ctx, SecretName(userExporter), 0)
	if err != nil {
		return fmt.Errorf("escrowed password of %s: %w", userExporter, err)
	}
	if err := setExporterURI(e.Paths.ExporterEnv, sv.Value, c.Port); err != nil {
		return err
	}
	if err := e.Sys.EnableNow(ctx, ExporterUnit); err != nil {
		return err
	}
	return e.Sys.Control(ctx, "restart", ExporterUnit) // re-read the env file
}

// ProbeExporterUp waits until mongodb_exporter reports mongodb_up 1.
func (e *Engine) ProbeExporterUp(ctx context.Context, within time.Duration) error {
	return e.probeExporter(ctx, within)
}
