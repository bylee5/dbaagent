package mssqlpatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestDownload(t *testing.T) {
	body := []byte("pretend installer")
	sum := sha256.Sum256(body)
	good := hex.EncodeToString(sum[:])
	sums := good + "  SQLServer2022-KB5000001-x64.exe\n" + strings.Repeat("0", 64) + "  SQLServer2022-KB5000002-x64.exe\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/windows/mssql2022-patch/SHA256SUMS":
			_, _ = w.Write([]byte(sums))
		case "/windows/mssql2022-patch/SQLServer2022-KB5000001-x64.exe", "/windows/mssql2022-patch/SQLServer2022-KB5000002-x64.exe":
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(body)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := Repo{BaseURL: srv.URL}
	ctx := context.Background()
	dir := t.TempDir()
	p := api.MSSQLPatch{File: "SQLServer2022-KB5000001-x64.exe", KB: "KB5000001", Build: "16.0.4175.1"}
	if n, err := r.Size(ctx, 16, p); err != nil || n != int64(len(body)) {
		t.Fatalf("size %d %v", n, err)
	}
	ok := func(context.Context, string) error { return nil }
	path, err := r.Download(ctx, 16, p, dir, ok)
	if err != nil || path != filepath.Join(dir, "KB5000001", p.File) {
		t.Fatalf("%s %v", path, err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(body) {
		t.Fatal("content")
	}
	// a bad signature removes the file
	_, err = r.Download(ctx, 16, p, dir, func(context.Context, string) error { return errors.New("NotSigned") })
	if err == nil {
		t.Fatal("a bad signature passed")
	}
	if _, serr := os.Stat(path); !os.IsNotExist(serr) {
		t.Fatal("the file stayed after a bad signature")
	}
	// a sha256 mismatch, a file not in SHA256SUMS
	p2 := api.MSSQLPatch{File: "SQLServer2022-KB5000002-x64.exe", KB: "KB5000002"}
	if _, err := r.Download(ctx, 16, p2, dir, ok); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("mismatch: %v", err)
	}
	p3 := api.MSSQLPatch{File: "SQLServer2022-KB5000003-x64.exe", KB: "KB5000003"}
	if _, err := r.Download(ctx, 16, p3, dir, ok); err == nil || !strings.Contains(err.Error(), "SHA256SUMS") {
		t.Fatalf("not listed: %v", err)
	}
	if err := Remove(dir, "KB5000001"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "KB5000001")); !os.IsNotExist(err) {
		t.Fatal("Remove left the directory")
	}
	if Remove(dir, "..") == nil {
		t.Fatal("Remove took a bad KB")
	}
}

func TestCheckSignature(t *testing.T) {
	ms := "Valid\r\nCN=Microsoft Corporation, O=Microsoft Corporation, L=Redmond, S=Washington, C=US\r\n"
	if err := checkSignature(ms, "x.exe"); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{
		"NotSigned\r\n\r\n",
		"HashMismatch\r\nCN=Microsoft Corporation, O=Microsoft Corporation\r\n",
		"Valid\r\nCN=Evil, O=Microsoft Corporation Ltd, C=US\r\n",
		"Valid\r\nCN=Microsoft Corporation, O=Contoso\r\n",
		"",
	} {
		if checkSignature(out, "x.exe") == nil {
			t.Errorf("accepted %q", out)
		}
	}
}

// TestAuthenticodeHere checks the real signature of this PC's SQL Server (Windows with SQL
// Server only): valid as installed, refused once a byte changes, refused unsigned.
func TestAuthenticodeHere(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	matches, _ := filepath.Glob(`C:\Program Files\Microsoft SQL Server\MSSQL*\MSSQL\Binn\sqlservr.exe`)
	if len(matches) == 0 {
		t.Skip("no SQL Server here")
	}
	ctx := context.Background()
	if err := Authenticode(ctx, matches[0]); err != nil {
		t.Fatalf("%s: %v", matches[0], err)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	tampered := filepath.Join(t.TempDir(), "sqlservr.exe")
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(tampered, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Authenticode(ctx, tampered); err == nil {
		t.Fatal("a changed byte still verified")
	} else {
		t.Log(err)
	}
	plain := filepath.Join(t.TempDir(), "plain.exe")
	_ = os.WriteFile(plain, []byte("MZ not signed"), 0o600)
	if err := Authenticode(ctx, plain); err == nil {
		t.Fatal("an unsigned file verified")
	} else {
		t.Log(err)
	}
}
