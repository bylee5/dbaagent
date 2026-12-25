package mongodb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Rotator changes the passwords of the agent's MongoDB accounts (credential_rotate,
// docs/credential-rotate.md 4.2) with updateUser through the driver: no password reaches a
// command line. MongoDB has no dual passwords, so the old one stops working at Apply.
type Rotator struct{ *Engine }

func (r Rotator) Managed() bool               { return r.Engine.Managed() }
func (Rotator) Accounts() []string            { return []string{userExporter, userBackup, userAdmin} }
func (Rotator) SecretName(acct string) string { return SecretName(acct) }

func (r Rotator) Current(_ context.Context, acct string) (string, error) {
	switch acct {
	case userAdmin, userBackup:
		s, err := loadSecrets(r.Paths.Secrets)
		if err != nil {
			return "", err
		}
		if acct == userAdmin {
			return s.Admin.Password, nil
		}
		return s.Backup.Password, nil
	case userExporter:
		return exporterPassword(r.Paths.ExporterEnv)
	}
	return "", fmt.Errorf("unknown account %s", acct)
}

// exporterPassword reads the password out of MONGODB_URI in the exporter's env file.
func exporterPassword(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if v, ok := strings.CutPrefix(l, "MONGODB_URI="); ok {
			u, err := url.Parse(strings.Trim(v, `"'`))
			if err != nil {
				return "", fmt.Errorf("%s: MONGODB_URI does not parse", path)
			}
			if pw, ok := u.User.Password(); ok {
				return pw, nil
			}
		}
	}
	return "", errors.New(path + ": no password in MONGODB_URI")
}

func (r Rotator) Check(ctx context.Context, acct, pw string) error {
	c, err := r.conf()
	if err != nil {
		return err
	}
	cl, err := connect(c.Port, acct, pw)
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.Background())
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := run(ctx, cl, "admin", bsonCmd("ping"), nil); err != nil {
		return errors.New(redact(err.Error(), pw))
	}
	return nil
}

func (r Rotator) Apply(ctx context.Context, acct, old, pw string) error {
	c, err := r.conf()
	if err != nil {
		return err
	}
	s, err := loadSecrets(r.Paths.Secrets)
	if err != nil {
		return err
	}
	adminPW := s.Admin.Password
	if acct == userAdmin && adminPW != old {
		// resuming or putting back: dba_admin's file may hold either value
		adminPW = old
	}
	cl, err := connect(c.Port, userAdmin, adminPW)
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.Background())
	err = run(ctx, cl, "admin", bson.D{{Key: "updateUser", Value: acct}, {Key: "pwd", Value: pw}}, nil)
	if err != nil {
		return fmt.Errorf("updateUser %s: %s", acct, redact(err.Error(), old, pw))
	}
	return nil
}

func (Rotator) Finish(context.Context, string) error { return nil }

func (r Rotator) Store(ctx context.Context, acct, pw string) (func(context.Context) error, error) {
	switch acct {
	case userAdmin, userBackup:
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
		s := secrets{Admin: account{User: userAdmin}, Backup: account{User: userBackup}}
		if !missing {
			if s, err = loadSecrets(r.Paths.Secrets); err != nil {
				return nil, err
			}
		}
		if acct == userAdmin {
			s.Admin.Password = pw
		} else {
			s.Backup.Password = pw
		}
		return undo, writePrivate(r.Paths.Secrets, s.render())
	case userExporter:
		prev, err := os.ReadFile(r.Paths.ExporterEnv)
		if err != nil {
			return nil, err
		}
		undo := func(ctx context.Context) error {
			if err := writeKeepingOwner(r.Paths.ExporterEnv, prev); err != nil {
				return err
			}
			return r.Sys.Control(ctx, "restart", ExporterUnit)
		}
		c, err := r.conf()
		if err != nil {
			return nil, err
		}
		if err := setExporterURI(r.Paths.ExporterEnv, pw, c.Port); err != nil {
			return undo, err
		}
		if err := r.Sys.Control(ctx, "restart", ExporterUnit); err != nil {
			return undo, err
		}
		if err := r.probeExporter(ctx, 30*time.Second); err != nil {
			return undo, fmt.Errorf("mongodb_exporter after the restart: %w", err)
		}
		return undo, nil
	}
	return nil, fmt.Errorf("unknown account %s", acct)
}

// writeKeepingOwner rewrites a package's file, keeping its owner and mode.
func writeKeepingOwner(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
