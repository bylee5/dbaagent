package vault

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	v, err := Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	aad := []byte("a1\x00mysql.dba_agent\x001")
	id, w, ct, err := v.Seal(aad, []byte("s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("s3cret")) {
		t.Fatal("plaintext visible")
	}
	got, err := v.Open(id, aad, w, ct)
	if err != nil || string(got) != "s3cret" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := v.Open(id, []byte("a2\x00mysql.dba_agent\x001"), w, ct); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("another owner's aad opened it: %v", err)
	}
	ct[len(ct)-1] ^= 1
	if _, err := v.Open(id, aad, w, ct); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("tampered ciphertext opened: %v", err)
	}
}

func TestOpenGuardsKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	if _, err := Open(path, []string{"deadbeefdeadbeef"}); err == nil {
		t.Fatal("created a new key although secrets exist")
	}
	v, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("key file mode %v", st.Mode())
	}
	if _, err := Open(path, []string{v.ID()}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, []string{"0000000000000000"}); err == nil {
		t.Fatal("opened with a key that does not match stored secrets")
	}
}

func TestRekeyAndInterruptedRekey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	v, _ := Open(path, nil)
	aad := []byte("x")
	id, w, ct, _ := v.Seal(aad, []byte("value"))

	r, err := v.BeginRekey()
	if err != nil {
		t.Fatal(err)
	}
	w2, err := r.Rewrap(id, aad, w)
	if err != nil {
		t.Fatal(err)
	}
	// crash before Commit, but after the rewrap committed: stored secrets use the new key
	v2, err := Open(path, []string{r.NewID})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v2.Open(r.NewID, aad, w2, ct); err != nil || string(got) != "value" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := os.Stat(path + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("path.new left behind")
	}

	// crash before the rewrap committed: the new key is dropped
	r2, _ := v2.BeginRekey()
	v3, err := Open(path, []string{v2.ID()})
	if err != nil || v3.ID() != v2.ID() || v3.ID() == r2.NewID {
		t.Fatalf("uncommitted rekey adopted: %v", err)
	}

	// normal path
	r3, _ := v3.BeginRekey()
	w3, _ := r3.Rewrap(v3.ID(), aad, w2)
	if err := r3.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, err := v3.Open(r3.NewID, aad, w3, ct); err != nil || string(got) != "value" {
		t.Fatalf("after commit: %q %v", got, err)
	}
}

func TestExportRestore(t *testing.T) {
	src := t.TempDir()
	key := filepath.Join(src, "master.key")
	cnf := filepath.Join(src, "mysql.cnf")
	os.WriteFile(key, []byte("0123456789abcdef0123456789abcdef"), 0o400)
	os.WriteFile(cnf, []byte("[client]\nuser=x\n"), 0o600)
	pass := "correct horse battery staple"
	b, err := Export([]string{key, cnf}, pass, 10)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("user=x")) || !bytes.HasPrefix(b, []byte("-----BEGIN AGE ENCRYPTED FILE-----")) {
		t.Fatal("backup is not encrypted/armored")
	}
	if _, err := Export([]string{key}, "short", 10); err == nil {
		t.Fatal("short passphrase accepted")
	}
	if _, err := Restore(b, "wrong passphrase!!", t.TempDir(), false); err == nil {
		t.Fatal("wrong passphrase accepted")
	}
	root := t.TempDir()
	files, err := Restore(b, pass, root, false)
	if err != nil || len(files) != 2 {
		t.Fatalf("%v %d", err, len(files))
	}
	got, _ := os.ReadFile(filepath.Join(root, strings.TrimPrefix(cnf, filepath.VolumeName(cnf))))
	if string(got) != "[client]\nuser=x\n" {
		t.Fatalf("restored %q", got)
	}
	if _, err := Restore(b, pass, root, false); err == nil {
		t.Fatal("overwrote existing files without force")
	}
	if _, err := Restore(b, pass, root, true); err != nil {
		t.Fatalf("force: %v", err)
	}
}
