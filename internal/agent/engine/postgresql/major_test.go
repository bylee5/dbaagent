package postgresql

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitArgs(t *testing.T) {
	for _, c := range []struct {
		row  map[string]any
		want string
		bad  bool
	}{
		{map[string]any{"enc": "UTF8", "datcollate": "C.UTF-8", "datctype": "C.UTF-8", "datlocprovider": "c", "checksums": "on", "walseg": "16MB"},
			"--encoding=UTF8 --lc-collate=C.UTF-8 --lc-ctype=C.UTF-8 --locale-provider=libc --data-checksums --wal-segsize=16 --auth-local=peer --auth-host=scram-sha-256", false},
		{map[string]any{"enc": "UTF8", "datcollate": "C.UTF-8", "datctype": "C.UTF-8", "datlocprovider": "b", "datlocale": "C.UTF-8", "checksums": "off", "walseg": "64MB"},
			"--encoding=UTF8 --lc-collate=C.UTF-8 --lc-ctype=C.UTF-8 --locale-provider=builtin --builtin-locale=C.UTF-8 --no-data-checksums --wal-segsize=64 --auth-local=peer --auth-host=scram-sha-256", false},
		{map[string]any{"enc": "UTF8", "datcollate": "en_US.UTF-8", "datctype": "en_US.UTF-8", "datlocprovider": "i", "daticulocale": "en-US", "checksums": "on"},
			"--encoding=UTF8 --lc-collate=en_US.UTF-8 --lc-ctype=en_US.UTF-8 --locale-provider=icu --icu-locale=en-US --data-checksums --auth-local=peer --auth-host=scram-sha-256", false},
		{map[string]any{"enc": "UTF8", "datcollate": "C", "datctype": "C", "datlocprovider": "x"}, "", true},
		{map[string]any{"datcollate": "C"}, "", true},
		{map[string]any{"enc": "UTF8", "datcollate": "C", "datctype": "C", "walseg": "lots"}, "", true},
	} {
		got, err := initArgs(c.row)
		if (err != nil) != c.bad || strings.Join(got, " ") != c.want {
			t.Errorf("%v: %v %v", c.row, got, err)
		}
	}
}

func TestUnlink(t *testing.T) {
	dir := t.TempDir()
	h := MajorUp{}
	ctl := dir + "/global/pg_control"
	mustWrite(t, ctl+".old", "x")
	h.unlink(dir)
	if !exists(ctl) || exists(ctl+".old") {
		t.Fatal("pg_control.old not put back")
	}
	h.unlink(dir) // nothing to do
	if !exists(ctl) {
		t.Fatal("pg_control lost")
	}
}

func mustWrite(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}
