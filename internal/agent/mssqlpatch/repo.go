// Package mssqlpatch reads the SQL Server patch repositories (docs/mssql-patch.md 3-4):
// windows/mssql<year>-patch/ with PATCHES.tsv, SHA256SUMS and the Microsoft installers.
package mssqlpatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Repo is the rpmbuilder repository base (agent.yaml repo_base_url).
type Repo struct {
	BaseURL string
	Client  *http.Client
}

func (r Repo) client() *http.Client {
	if r.Client != nil {
		return r.Client
	}
	return &http.Client{Timeout: 2 * time.Hour}
}

func loopback(h string) bool { return h == "127.0.0.1" || h == "::1" || h == "localhost" }

// Base is windows/<repo>/ of a SQL Server major, with a trailing slash.
func (r Repo) Base(major int) (string, error) {
	id := api.MSSQLPatchRepo(major)
	if id == "" {
		return "", fmt.Errorf("SQL Server major %d has no patch repository (2019 and 2022 only)", major)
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

func (r Repo) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return resp, nil
}

func (r Repo) text(ctx context.Context, major int, name string) (string, error) {
	base, err := r.Base(major)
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

// List reads PATCHES.tsv of a major. A repository without it (not published yet) is an
// empty list.
func (r Repo) List(ctx context.Context, major int) ([]api.MSSQLPatch, error) {
	t, err := r.text(ctx, major, "PATCHES.tsv")
	if err != nil {
		if strings.Contains(err.Error(), "404") {
			return nil, nil
		}
		return nil, err
	}
	return api.ParseMSSQLPatches(t)
}

// Sums reads SHA256SUMS of a major: file name → sha256.
func (r Repo) Sums(ctx context.Context, major int) (map[string]string, error) {
	t, err := r.text(ctx, major, "SHA256SUMS")
	if err != nil {
		return nil, err
	}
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

// Cache keeps each major's PATCHES.tsv for Every (default 6 hours, like the packages'
// newest builds), and asks again after Retry when the repository could not be read.
type Cache struct {
	Repo  Repo
	Every time.Duration
	Retry time.Duration
	Now   func() time.Time

	mu   sync.Mutex
	seen map[int]cacheEntry
}

type cacheEntry struct {
	list []api.MSSQLPatch
	at   time.Time // when the repository last answered
	next time.Time
}

// Patches returns the major's patches and when the repository gave them (zero: never).
func (c *Cache) Patches(ctx context.Context, major int) ([]api.MSSQLPatch, time.Time) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[int]cacheEntry{}
	}
	e, ok := c.seen[major]
	if ok && now().Before(e.next) {
		return e.list, e.at
	}
	list, err := c.Repo.List(ctx, major)
	if err != nil {
		e.next = now().Add(or(c.Retry, 30*time.Minute))
		c.seen[major] = e
		return e.list, e.at
	}
	e = cacheEntry{list: list, at: now(), next: now().Add(or(c.Every, 6*time.Hour))}
	c.seen[major] = e
	return e.list, e.at
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
