package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/config"
)

func TestFinishRenewal(t *testing.T) {
	write := func(dir string, files map[string]string) {
		for n, c := range files {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(dir, n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	cases := []struct {
		name          string
		files         map[string]string
		wantKey, want string
	}{
		{"nothing pending", map[string]string{keyFile: "k0", certFile: "c0"}, "k0", "c0"},
		{"crash before the certificate arrived",
			map[string]string{keyFile: "k0", certFile: "c0", keyFile + nextSfx: "k1"}, "k0", "c0"},
		{"crash before promotion",
			map[string]string{keyFile: "k0", certFile: "c0", keyFile + nextSfx: "k1", certFile + nextSfx: "c1"}, "k1", "c1"},
		{"crash between the two renames",
			map[string]string{keyFile: "k1", certFile: "c0", certFile + nextSfx: "c1"}, "k1", "c1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(dir, tc.files)
			for range 2 { // idempotent
				if err := finishRenewal(dir); err != nil {
					t.Fatal(err)
				}
			}
			if k, c := read(dir, keyFile), read(dir, certFile); k != tc.wantKey || c != tc.want {
				t.Fatalf("got key=%s cert=%s, want %s %s", k, c, tc.wantKey, tc.want)
			}
			for _, n := range []string{keyFile + nextSfx, certFile + nextSfx} {
				if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
					t.Fatalf("%s left behind", n)
				}
			}
		})
	}
}

// An agent without a certificate and without a bootstrap token cannot enroll by waiting: the
// error is final, so dba-agent exits 78 and systemd does not restart it.
func TestEnrollWithoutToken(t *testing.T) {
	err := Enroll(context.Background(), config.Config{StateDir: t.TempDir(), ControllerURL: "https://127.0.0.1:1"})
	if !errors.Is(err, ErrNoToken) {
		t.Fatalf("got %v, want ErrNoToken", err)
	}
}
