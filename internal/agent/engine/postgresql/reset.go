package postgresql

import (
	"context"
	"os"
)

// Installed reports whether a PostgreSQL server is on the host: its configuration and psql.
func (r Rotator) Installed(context.Context) bool {
	if _, err := os.Stat(r.Paths.Conf); err != nil {
		return false
	}
	_, err := os.Stat(r.bin("psql"))
	return err == nil
}

// Reset sets new passwords without the current ones. ALTER ROLE already runs as the postgres
// role over peer authentication, so nothing restarts (docs/credential-reset.md 3.2).
func (r Rotator) Reset(ctx context.Context, pws map[string]string, prog func(string)) (map[string]error, error) {
	prog("ALTER ROLE over peer authentication (no restart)")
	perAcct := map[string]error{}
	for a, pw := range pws {
		if err := r.Apply(ctx, a, "", pw); err != nil {
			perAcct[a] = err
		}
	}
	return perAcct, nil
}

// Recover has nothing to undo: Reset does not stop the server.
func (Rotator) Recover(context.Context) error { return nil }
