package mssqlpatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Verifier checks a downloaded installer's signature.
type Verifier func(ctx context.Context, path string) error

// Size is the installer's size from the repository (Content-Length of a HEAD), 0 when the
// repository does not say.
func (r Repo) Size(ctx context.Context, major int, p api.MSSQLPatch) (int64, error) {
	base, err := r.Base(major)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, base+p.File, nil)
	if err != nil {
		return 0, err
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HEAD %s: %s", base+p.File, resp.Status)
	}
	if resp.ContentLength < 0 {
		return 0, nil
	}
	return resp.ContentLength, nil
}

// Download fetches the patch into dir\<KB>\<file> and checks it: its sha256 against
// SHA256SUMS, then verify (the Microsoft signature, docs/mssql-patch.md 4.2). A file that
// fails a check is removed.
func (r Repo) Download(ctx context.Context, major int, p api.MSSQLPatch, dir string, verify Verifier) (string, error) {
	if !api.ValidKB(p.KB) || filepath.Base(p.File) != p.File {
		return "", fmt.Errorf("bad patch %s %s", p.KB, p.File)
	}
	sums, err := r.Sums(ctx, major)
	if err != nil {
		return "", err
	}
	want, ok := sums[p.File]
	if !ok {
		return "", fmt.Errorf("%s is not in windows/%s/SHA256SUMS", p.File, api.MSSQLPatchRepo(major))
	}
	base, _ := r.Base(major)
	resp, err := r.get(ctx, base+p.File)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	kbDir := filepath.Join(dir, p.KB)
	if err := os.MkdirAll(kbDir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(kbDir, p.File)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, 4<<30))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(dst)
		return "", fmt.Errorf("sha256 of %s is %s, SHA256SUMS says %s", p.File, got, want)
	}
	if verify == nil {
		verify = Authenticode
	}
	if err := verify(ctx, dst); err != nil {
		os.Remove(dst)
		return "", err
	}
	return dst, nil
}

// Remove deletes dir\<KB> after the patch (done or not).
func Remove(dir, kb string) error {
	if !api.ValidKB(kb) {
		return fmt.Errorf("bad KB %q", kb)
	}
	return os.RemoveAll(filepath.Join(dir, kb))
}

// Authenticode checks that path has a valid Authenticode signature of Microsoft Corporation,
// with PowerShell's Get-AuthenticodeSignature (the path goes in an environment variable, not
// in the command).
func Authenticode(ctx context.Context, path string) error {
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		return errors.New("checking the signature needs Windows PowerShell")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command",
		`$s = Get-AuthenticodeSignature -LiteralPath $env:DBA_PATCH_FILE; [string]$s.Status; [string]$s.SignerCertificate.Subject`)
	cmd.Env = append(os.Environ(), "DBA_PATCH_FILE="+path)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("Get-AuthenticodeSignature %s: %w", filepath.Base(path), err)
	}
	return checkSignature(string(out), filepath.Base(path))
}

// checkSignature reads the two lines Authenticode prints: the status and the signer.
func checkSignature(out, name string) error {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(out), "\r", ""), "\n")
	status, subject := "", ""
	if len(lines) > 0 {
		status = strings.TrimSpace(lines[0])
	}
	if len(lines) > 1 {
		subject = strings.TrimSpace(lines[1])
	}
	if status != "Valid" {
		return fmt.Errorf("%s: Authenticode signature is %q, not Valid", name, status)
	}
	if !microsoft(subject) {
		return fmt.Errorf("%s: signed by %q, not Microsoft Corporation", name, subject)
	}
	return nil
}

// microsoft reports a subject whose organization is Microsoft Corporation.
func microsoft(subject string) bool {
	for _, part := range strings.Split(subject, ",") {
		if strings.TrimSpace(part) == "O=Microsoft Corporation" {
			return true
		}
	}
	return false
}
