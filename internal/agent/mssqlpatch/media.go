package mssqlpatch

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The install media repositories windows/mssql<year>/ (docs/mssql-install.md 2).

// MediaBase is the URL of a year's media repository, with a trailing slash.
func (r Repo) MediaBase(year int) (string, error) {
	id := api.MSSQLMediaRepo(year)
	if id == "" {
		return "", fmt.Errorf("SQL Server %d has no media repository (2019 and 2022 only)", year)
	}
	u, err := url.Parse(strings.TrimRight(r.BaseURL, "/"))
	if err != nil || u.Host == "" {
		return "", errors.New("repo_base_url is not set")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return "", errors.New("repo_base_url must be https")
	}
	return u.String() + "/windows/" + id + "/", nil
}

func (r Repo) mediaText(ctx context.Context, year int, name string) (string, error) {
	base, err := r.MediaBase(year)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := r.get(ctx, base+name)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(b), err
}

// MediaSums reads the media repository's SHA256SUMS.
func (r Repo) MediaSums(ctx context.Context, year int) (map[string]string, error) {
	t, err := r.mediaText(ctx, year, "SHA256SUMS")
	if err != nil {
		return nil, err
	}
	return parseSums(t)
}

func parseSums(t string) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(t))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && len(f[0]) == 64 {
			out[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return out, sc.Err()
}

// Media finds the ISO of a build (LATEST when "") and edition: its name, build and size.
func (r Repo) Media(ctx context.Context, year int, build, edition string) (name, b string, size int64, err error) {
	if build == "" {
		t, err := r.mediaText(ctx, year, "LATEST")
		if err != nil {
			return "", "", 0, fmt.Errorf("windows/%s/LATEST: %w", api.MSSQLMediaRepo(year), err)
		}
		build = strings.TrimSpace(t)
	}
	if !api.ValidBuild(build) || api.BuildMajor(build) != api.MSSQLMajorOf(year) {
		return "", "", 0, fmt.Errorf("windows/%s: %q is not a SQL Server %d build", api.MSSQLMediaRepo(year), build, year)
	}
	sums, err := r.MediaSums(ctx, year)
	if err != nil {
		return "", "", 0, err
	}
	name = api.MSSQLMediaName(year, build, edition)
	if _, ok := sums[name]; !ok {
		var have []string
		for n := range sums {
			if _, _, _, ok := api.ParseMSSQLMedia(n); ok {
				have = append(have, n)
			}
		}
		return "", "", 0, fmt.Errorf("%s is not in windows/%s/SHA256SUMS (have: %s)", name, api.MSSQLMediaRepo(year), orNone(have))
	}
	base, _ := r.MediaBase(year)
	size, err = r.head(ctx, base+name)
	return name, build, size, err
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

func (r Repo) head(ctx context.Context, u string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HEAD %s: %s", u, resp.Status)
	}
	return max(resp.ContentLength, 0), nil
}

// DownloadMedia saves the ISO into dir and checks its SHA256. The signature is checked on
// the mounted setup.exe (SetupCheck).
func (r Repo) DownloadMedia(ctx context.Context, year int, name, dir string) (string, error) {
	if _, _, _, ok := api.ParseMSSQLMedia(name); !ok {
		return "", fmt.Errorf("bad media name %q", name)
	}
	sums, err := r.MediaSums(ctx, year)
	if err != nil {
		return "", err
	}
	want, ok := sums[name]
	if !ok {
		return "", fmt.Errorf("%s is not in windows/%s/SHA256SUMS", name, api.MSSQLMediaRepo(year))
	}
	base, _ := r.MediaBase(year)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	return dst, r.fetch(ctx, base+name, dst, want, 8<<30)
}

// fetch downloads u to dst and checks its sha256; dst is removed when it does not match.
func (r Repo) fetch(ctx context.Context, u, dst, want string, limit int64) error {
	resp, err := r.get(ctx, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, limit))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(dst)
		return fmt.Errorf("sha256 of %s is %s, SHA256SUMS says %s", filepath.Base(dst), got, want)
	}
	return nil
}

// SQLBuild turns a SQL Server file version (2022.0160.1000.06) into its build (16.0.1000.6);
// a plain build passes through; "" when neither.
func SQLBuild(v string) string {
	fields := strings.Fields(v)
	if len(fields) == 0 {
		return ""
	}
	f := strings.Split(fields[0], ".")
	if len(f) != 4 {
		return ""
	}
	n := make([]int, 4)
	for i, s := range f {
		x, err := strconv.Atoi(s)
		if err != nil || x < 0 {
			return ""
		}
		n[i] = x
	}
	if n[0] >= 2000 {
		return fmt.Sprintf("%d.%d.%d.%d", n[1]/10, n[1]%10, n[2], n[3])
	}
	return fmt.Sprintf("%d.%d.%d.%d", n[0], n[1], n[2], n[3])
}
