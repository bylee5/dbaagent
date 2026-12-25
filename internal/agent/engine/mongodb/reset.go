package mongodb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	// ResetUnit is the transient unit mongod runs in without authentication during
	// credential_reset (docs/credential-reset.md 3.2).
	ResetUnit = "dba-agent-reset-mongod"
	// resetPort is where the standalone mongod listens, on 127.0.0.1 only.
	resetPort = 27199
)

// MongodBin is the rpmbuilder mongod.
var MongodBin = "/opt/mongodb/bin/mongod"

// Installed reports whether a MongoDB server is on the host: mongod.conf and mongod.
func (r Rotator) Installed(context.Context) bool {
	if _, err := os.Stat(r.Paths.Conf); err != nil {
		return false
	}
	_, err := os.Stat(MongodBin)
	return err == nil
}

// Reset sets new passwords without the current ones: mongod is restarted standalone (no
// replica set, no authentication) on 127.0.0.1 and a spare port in a transient unit as the
// mongodb user, the users are updated, and the server unit is started again. The change is
// not in the oplog: rs0 has one member (docs/credential-reset.md 3.2).
func (r Rotator) Reset(ctx context.Context, pws map[string]string, prog func(string)) (map[string]error, error) {
	if r.Sys == nil {
		return nil, errors.New("credential_reset needs systemd")
	}
	c, err := r.conf()
	if err != nil {
		return nil, err
	}
	prog("stopping " + Unit)
	if err := r.Sys.Control(ctx, "stop", Unit); err != nil {
		return nil, err
	}
	argv := []string{"runuser", "-u", "mongodb", "--", MongodBin, "--dbpath", c.DBPath,
		"--port", strconv.Itoa(resetPort), "--bind_ip", "127.0.0.1"}
	prog(fmt.Sprintf("starting mongod standalone without authentication on 127.0.0.1:%d", resetPort))
	if err := r.Sys.Launch(ctx, ResetUnit, "dba-agent credential_reset: mongod without authentication", argv); err != nil {
		return nil, errors.Join(err, r.Recover(ctx))
	}
	perAcct, err := r.resetIn(ctx, pws)
	prog("starting " + Unit + " again")
	if rerr := r.Recover(ctx); rerr != nil {
		return perAcct, errors.Join(err, rerr)
	}
	if werr := waitPing(ctx, c.Port, 3*time.Minute, nil); werr != nil {
		return perAcct, errors.Join(err, fmt.Errorf("%s after the reset: %w", Unit, werr))
	}
	return perAcct, err
}

func (r Rotator) resetIn(ctx context.Context, pws map[string]string) (map[string]error, error) {
	running := func() (bool, string) {
		up, failed, _ := r.Sys.UnitState(ctx, ResetUnit)
		if failed {
			return false, r.Sys.UnitLog(ctx, ResetUnit)
		}
		return up, ""
	}
	if err := waitPing(ctx, resetPort, 3*time.Minute, running); err != nil {
		return nil, fmt.Errorf("mongod without authentication: %w", err)
	}
	cl, err := connect(resetPort, "", "")
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.Background())
	perAcct := map[string]error{}
	for a, pw := range pws {
		if err := run(ctx, cl, "admin", bson.D{{Key: "updateUser", Value: a}, {Key: "pwd", Value: pw}}, nil); err != nil {
			perAcct[a] = fmt.Errorf("updateUser %s: %s", a, redact(err.Error(), pw))
		}
	}
	return perAcct, nil
}

// waitPing waits until a mongod on 127.0.0.1:port answers ping (no login needed). alive, when
// set, reports whether the process is still there.
func waitPing(ctx context.Context, port int, wait time.Duration, alive func() (bool, string)) error {
	start := time.Now()
	for {
		cl, err := connect(port, "", "")
		if err == nil {
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = run(pctx, cl, "admin", bsonCmd("ping"), nil)
			cancel()
			_ = cl.Disconnect(context.Background())
			if err == nil {
				return nil
			}
		}
		if alive != nil && time.Since(start) > 10*time.Second {
			if up, log := alive(); !up {
				return fmt.Errorf("it is not running: %s %s", strings.TrimSpace(log), err)
			}
		}
		if time.Since(start) > wait {
			return fmt.Errorf("no answer on port %d within %s: %v", port, wait, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Recover stops the standalone mongod (SIGTERM: a clean shutdown) and starts the server unit.
func (r Rotator) Recover(ctx context.Context) error {
	if r.Sys == nil {
		return nil
	}
	switch running, failed, _ := r.Sys.UnitState(ctx, ResetUnit); {
	case running:
		if err := r.Sys.Control(ctx, "stop", ResetUnit+".service"); err != nil {
			return err
		}
	case failed:
		_ = r.Sys.UnitLog(ctx, ResetUnit)
	}
	return r.Sys.Control(ctx, "start", Unit)
}
