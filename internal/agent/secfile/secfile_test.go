package secfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFilePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	p := filepath.Join(dir, "mssql.cnf")
	if err := WriteFile(p, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(p, []byte("b")); err != nil { // replace
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "b" {
		t.Fatalf("read %q %v", b, err)
	}
	for _, x := range []string{p, dir} {
		ok, err := Private(x)
		if err != nil || !ok {
			t.Fatalf("%s private=%v err=%v", x, ok, err)
		}
	}
	if _, err := os.Stat(p + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temporary file left")
	}
}
