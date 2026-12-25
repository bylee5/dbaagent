package vault

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const pass = "correct horse battery staple"

func TestSealedMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	v, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	aad := []byte("a1\x00mysql.dba_agent\x001")
	id, w, ct, err := v.Seal(aad, []byte("s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := v.SealWith("short", 10); err == nil {
		t.Fatal("short passphrase accepted")
	}
	if err := v.SealWith(pass, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the plain key file is still there")
	}
	if v.Sealed() || !v.SealedMode() {
		t.Fatal("the running vault must stay open in sealed mode")
	}
	if _, err := v.BeginRekey(); err == nil {
		t.Fatal("rekey in sealed mode")
	}

	// a restart: sealed until unsealed
	v2, err := Open(path, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if !v2.Sealed() {
		t.Fatal("not sealed after a restart")
	}
	if _, err := v2.Open(id, aad, w, ct); !errors.Is(err, ErrSealed) {
		t.Fatalf("open while sealed: %v", err)
	}
	if _, _, _, err := v2.Seal(aad, []byte("x")); !errors.Is(err, ErrSealed) {
		t.Fatalf("seal while sealed: %v", err)
	}
	if _, err := v2.Key(); !errors.Is(err, ErrSealed) {
		t.Fatal("key readable while sealed")
	}
	if err := v2.Unseal("wrong passphrase here!"); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	if err := v2.Unseal(pass); err != nil {
		t.Fatal(err)
	}
	if got, err := v2.Open(id, aad, w, ct); err != nil || string(got) != "s3cret" {
		t.Fatalf("%q %v", got, err)
	}

	// back to file mode
	if err := v2.DisableSeal(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + SealedSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("sealed file left behind")
	}
	v3, err := Open(path, []string{id})
	if err != nil || v3.Sealed() || v3.SealedMode() {
		t.Fatalf("file mode after disable: %v", err)
	}
}

func TestUnsealChecksKeyID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	v, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.SealWith(pass, 10); err != nil {
		t.Fatal(err)
	}
	v2, err := Open(path, []string{"0000000000000000"})
	if err != nil {
		t.Fatal(err)
	}
	if err := v2.Unseal(pass); err == nil || !v2.Sealed() {
		t.Fatalf("a key that does not open the stored secrets was accepted: %v", err)
	}
}
