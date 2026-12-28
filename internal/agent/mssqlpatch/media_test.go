package mssqlpatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMedia: LATEST, SHA256SUMS and the download of the install media (docs/mssql-install.md 2).
func TestMedia(t *testing.T) {
	iso := []byte("not really an iso")
	sum := sha256.Sum256(iso)
	name := "mssql-2022-16.0.1000.6-standard-x64.iso"
	files := map[string]string{
		"/windows/mssql2022/LATEST":     "16.0.1000.6\n",
		"/windows/mssql2022/SHA256SUMS": hex.EncodeToString(sum[:]) + "  " + name + "\n" + strings.Repeat("0", 64) + "  install-mssql.ps1\n",
		"/windows/mssql2022/" + name:    string(iso),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(b))
		}
	}))
	defer srv.Close()
	r := Repo{BaseURL: srv.URL}
	ctx := context.Background()

	n, b, size, err := r.Media(ctx, 2022, "", "standard")
	if err != nil || n != name || b != "16.0.1000.6" || size != int64(len(iso)) {
		t.Fatalf("latest: %q %q %d %v", n, b, size, err)
	}
	if _, _, _, err := r.Media(ctx, 2022, "", "developer"); err == nil || !strings.Contains(err.Error(), "have: "+name) {
		t.Fatalf("no developer media: %v", err)
	}
	if _, _, _, err := r.Media(ctx, 2022, "15.0.2000.5", "standard"); err == nil {
		t.Fatal("a 2019 build in the 2022 repository")
	}
	if _, _, _, err := r.Media(ctx, 2019, "", "standard"); err == nil || !strings.Contains(err.Error(), "LATEST") {
		t.Fatalf("no 2019 repository: %v", err)
	}
	dir := t.TempDir()
	p, err := r.DownloadMedia(ctx, 2022, name, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(iso) {
		t.Fatal("content")
	}
	files["/windows/mssql2022/"+name] = "tampered"
	if _, err := r.DownloadMedia(ctx, 2022, name, dir); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("a mismatching download stays")
	}
	if _, err := r.DownloadMedia(ctx, 2022, `..\x.iso`, dir); err == nil {
		t.Fatal("a bad name")
	}
	if _, err := (Repo{BaseURL: "http://repo.example.com"}).MediaBase(2022); err == nil {
		t.Fatal("plain http to a remote repository")
	}
}

func TestSQLBuild(t *testing.T) {
	for in, want := range map[string]string{
		"2022.0160.1000.06":                 "16.0.1000.6",
		"2019.0150.2000.05 ((SQL15_RTM).x)": "15.0.2000.5",
		"16.0.4175.1":                       "16.0.4175.1",
		"":                                  "",
		"1.2.3":                             "",
		"a.b.c.d":                           "",
	} {
		if got := SQLBuild(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// TestMountHere builds a small ISO holding this PC's sqlservr.exe as setup.exe, mounts it and
// reads the version and the signature from the mounted copy (needs Windows and an administrator).
func TestMountHere(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	matches, _ := filepath.Glob(`C:\Program Files\Microsoft SQL Server\MSSQL*\MSSQL\Binn\sqlservr.exe`)
	if len(matches) == 0 {
		t.Skip("no SQL Server here")
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "setup.exe"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	iso := filepath.Join(t.TempDir(), "test.iso")
	if _, err := powershell(ctx, 2*time.Minute, `$ErrorActionPreference = 'Stop'
$fs = New-Object -ComObject IMAPI2FS.MsftFileSystemImage
$fs.FileSystemsToCreate = 4; $fs.VolumeName = 'DBATEST'
$fs.Root.AddTree($env:DBA_SRC, $false)
$img = $fs.CreateResultImage()
$cp = New-Object CodeDom.Compiler.CompilerParameters
$cp.CompilerOptions = '/unsafe'
if (-not ('ISOWrite' -as [type])) { Add-Type -CompilerParameters $cp -TypeDefinition @'
public class ISOWrite { public unsafe static void Save(string path, object stream, int block, int count) {
  int bytes = 0; byte[] buf = new byte[block]; var ptr = (System.IntPtr)(&bytes);
  var o = System.IO.File.OpenWrite(path); var i = stream as System.Runtime.InteropServices.ComTypes.IStream;
  while (count-- > 0) { i.Read(buf, block, ptr); o.Write(buf, 0, bytes); } o.Flush(); o.Close(); } }
'@ }
[ISOWrite]::Save($env:DBA_OUT, $img.ImageStream, $img.BlockSize, $img.TotalBlocks)`, "DBA_SRC="+src, "DBA_OUT="+iso); err != nil {
		t.Skipf("cannot build an ISO here: %v", err)
	}
	root, dismount, err := MountISO(ctx, iso)
	if err != nil {
		t.Skipf("cannot mount here (administrator?): %v", err)
	}
	defer dismount()
	setup := filepath.Join(root, "setup.exe")
	builds, err := FileBuilds(ctx, setup)
	if err != nil || len(builds) == 0 {
		t.Fatalf("builds %v %v", builds, err)
	}
	want, _ := FileBuilds(ctx, matches[0])
	if !slices.Equal(builds, want) {
		t.Fatalf("mounted %v, original %v", builds, want)
	}
	if err := Authenticode(ctx, setup); err != nil {
		t.Fatal(err)
	}
	t.Logf("mounted at %s: setup.exe %v, signed by Microsoft", root, builds)
}
