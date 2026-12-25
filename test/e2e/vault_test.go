package e2e

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/server"
	"github.com/bylee5/dbaagent/internal/controller/vault"
)

func (e *env) enrolledClient(t *testing.T, host string) *client.Client {
	t.Helper()
	cfg := e.agentConfig(t, host, api.EnvDev)
	if err := client.Enroll(e.ctx, cfg); err != nil {
		t.Fatal(err)
	}
	c, err := client.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestVault(t *testing.T) {
	e := startController(t)
	a := e.enrolledClient(t, "db-v1")
	b := e.enrolledClient(t, "db-v2")

	for _, pw := range []string{"first-password", "second-password"} {
		if _, err := a.PutSecret(e.ctx, "mysql.dba_agent", pw); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.PutSecret(e.ctx, "mysql.dba_agent", "b-password"); err != nil {
		t.Fatal(err)
	}

	t.Run("agent reads its own versions", func(t *testing.T) {
		if v, err := a.GetSecret(e.ctx, "mysql.dba_agent", 0); err != nil || v.Value != "second-password" || v.Version != 2 {
			t.Fatalf("latest: %+v %v", v, err)
		}
		if v, _ := a.GetSecret(e.ctx, "mysql.dba_agent", 1); v.Value != "first-password" {
			t.Fatalf("version 1: %+v", v)
		}
	})

	t.Run("agent cannot read or write another host's secrets", func(t *testing.T) {
		own := b.AgentID
		b.AgentID = a.AgentID // b's certificate, a's path
		defer func() { b.AgentID = own }()
		var se *client.StatusError
		if _, err := b.GetSecret(e.ctx, "mysql.dba_agent", 0); !errors.As(err, &se) || se.Code != 403 {
			t.Fatalf("read: %v", err)
		}
		if _, err := b.PutSecret(e.ctx, "mysql.dba_agent", "hijack"); !errors.As(err, &se) || se.Code != 403 {
			t.Fatalf("write: %v", err)
		}
	})

	t.Run("values are encrypted at rest", func(t *testing.T) {
		rec, err := e.store.GetSecret(e.ctx, a.AgentID, "mysql.dba_agent", 0)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(rec.Ciphertext, []byte("second-password")) || bytes.Contains(rec.WrappedDEK, []byte("second-password")) {
			t.Fatal("plaintext stored")
		}
	})

	t.Run("operator lists metadata and an admin reads a value", func(t *testing.T) {
		l, err := e.op.ListSecrets(e.ctx, "db-v1")
		if err != nil || len(l) != 2 || l[0].Hostname != "db-v1" {
			t.Fatalf("%+v %v", l, err)
		}
		v, err := e.op.ReadSecret(e.ctx, "db-v1", "mysql.dba_agent", 1)
		if err != nil || v.Value != "first-password" {
			t.Fatalf("%+v %v", v, err)
		}
	})

	t.Run("rekey keeps every secret readable", func(t *testing.T) {
		before, _ := os.ReadFile(e.cfg.MasterKeyFile)
		r, err := e.op.Rekey(e.ctx)
		if err != nil || r.Rewrapped != 3 {
			t.Fatalf("%+v %v", r, err)
		}
		after, _ := os.ReadFile(e.cfg.MasterKeyFile)
		if bytes.Equal(before, after) {
			t.Fatal("key file unchanged")
		}
		if v, err := a.GetSecret(e.ctx, "mysql.dba_agent", 1); err != nil || v.Value != "first-password" {
			t.Fatalf("after rekey: %+v %v", v, err)
		}
		if ids, _ := e.store.SecretKeyIDs(e.ctx); len(ids) != 1 || ids[0] != r.KeyID {
			t.Fatalf("key ids %v, want %s", ids, r.KeyID)
		}
	})

	t.Run("controller refuses a master key that cannot open the escrow", func(t *testing.T) {
		cfg := e.cfg
		cfg.MasterKeyFile = filepath.Join(t.TempDir(), "other.key")
		if err := os.WriteFile(cfg.MasterKeyFile, bytes.Repeat([]byte{7}, 32), 0o400); err != nil {
			t.Fatal(err)
		}
		if _, err := server.OpenVault(e.ctx, cfg, e.store); err == nil {
			t.Fatal("opened with a foreign key")
		}
		cfg.MasterKeyFile = filepath.Join(t.TempDir(), "missing.key")
		if _, err := server.OpenVault(e.ctx, cfg, e.store); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("missing key with secrets in use: %v", err)
		}
	})

	t.Run("key backup restores a working master key", func(t *testing.T) {
		pass := "a long enough passphrase"
		if _, err := e.op.ExportKeys(e.ctx, "short"); err == nil {
			t.Fatal("short passphrase accepted")
		}
		r, err := e.op.ExportKeys(e.ctx, pass)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(r.Backup, "BEGIN EC PRIVATE KEY") || len(r.Files) != 3 {
			t.Fatalf("backup not encrypted or wrong files: %v", r.Files)
		}
		root := t.TempDir()
		if _, err := vault.Restore([]byte(r.Backup), pass, root, false); err != nil {
			t.Fatal(err)
		}
		cfg := e.cfg
		cfg.MasterKeyFile = filepath.Join(root, strings.TrimPrefix(e.cfg.MasterKeyFile, filepath.VolumeName(e.cfg.MasterKeyFile)))
		v, err := server.OpenVault(e.ctx, cfg, e.store)
		if err != nil {
			t.Fatalf("restored key does not open the escrow: %v", err)
		}
		rec, _ := e.store.GetSecret(e.ctx, a.AgentID, "mysql.dba_agent", 0)
		plain, err := v.Open(rec.KeyID, []byte(a.AgentID+"\x00mysql.dba_agent\x002"), rec.WrappedDEK, rec.Ciphertext)
		if err != nil || string(plain) != "second-password" {
			t.Fatalf("%q %v", plain, err)
		}
	})
}

// TestVaultSealed: a controller that starts with only master.key.sealed refuses secrets with
// 503 until an admin unseals it (docs/credential-reset.md 4).
func TestVaultSealed(t *testing.T) {
	const pass = "a long enough passphrase"
	keyDir := t.TempDir()
	keyFile := filepath.Join(keyDir, "master.key")
	v, err := vault.Open(keyFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.SealWith(pass, 10); err != nil {
		t.Fatal(err)
	}
	e := startController(t, func(c *ctrlcfg.Config) { c.MasterKeyFile = keyFile })
	a := e.enrolledClient(t, "db-s1")

	st, err := e.op.VaultStatus(e.ctx)
	if err != nil || !st.Sealed || st.Mode != "sealed" {
		t.Fatalf("%+v %v", st, err)
	}
	var se *client.StatusError
	if _, err := a.PutSecret(e.ctx, "mysql.dba_agent", "pw"); !errors.As(err, &se) || se.Code != 503 {
		t.Fatalf("put while sealed: %v", err)
	}
	if _, err := e.op.ExportKeys(e.ctx, pass); err == nil {
		t.Fatal("key backup while sealed")
	}
	if _, err := e.op.VaultUnseal(e.ctx, "the wrong passphrase!"); err == nil {
		t.Fatal("wrong passphrase unsealed")
	}
	if st, err = e.op.VaultUnseal(e.ctx, pass); err != nil || st.Sealed || st.KeyID == "" {
		t.Fatalf("unseal: %+v %v", st, err)
	}
	if _, err := a.PutSecret(e.ctx, "mysql.dba_agent", "pw"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.op.Rekey(e.ctx); err == nil {
		t.Fatal("rekey in sealed mode")
	}
	r, err := e.op.ExportKeys(e.ctx, pass)
	if err != nil || len(r.Files) != 3 {
		t.Fatalf("export from memory: %+v %v", r.Files, err)
	}
	if st, err = e.op.VaultSeal(e.ctx, "", true); err != nil || st.Mode != "file" {
		t.Fatalf("disable: %+v %v", st, err)
	}
	if _, err := os.Stat(keyFile); err != nil {
		t.Fatal("master.key not written back")
	}
	if st, err = e.op.VaultSeal(e.ctx, pass, false); err != nil || st.Mode != "sealed" || st.Sealed {
		t.Fatalf("seal: %+v %v", st, err)
	}
	if e.alerts.count("unsealed the controller vault") != 1 {
		t.Fatal("no alert for the unseal")
	}
}
