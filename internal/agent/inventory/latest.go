package inventory

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Defaults of Latest: the repository is asked every 6 hours (docs/webui.md 6.1), and again
// after 30 minutes when it could not be read.
const (
	LatestEvery = 6 * time.Hour
	LatestRetry = 30 * time.Minute
)

// RepoOf names the repository whose newest build is reported for an installed package: the
// installed major's for the engines, dba-agent's own, the tools' (tool_update), the exporters'. "" for the
// packages not looked up.
func RepoOf(name string, n pkgmgr.NEVRA) string {
	switch name {
	case catalog.AgentPackage:
		return catalog.AgentRepo
	case "mysql", "mongodb":
		if p := strings.SplitN(n.Version, ".", 3); len(p) >= 2 {
			return name + p[0] + p[1]
		}
	}
	if t, ok := catalog.ToolByPackage(name); ok {
		return t.Repo
	}
	for _, e := range catalog.Exporters {
		if e.Package == name {
			return e.Repo
		}
	}
	return ""
}

// Latest finds the newest build of a package in its repository, the way pkg_versions does:
// from a private repository directory, so nothing on the host changes. Answers are kept for
// Every, so the inventory, sent much more often, does not query the repository each time.
type Latest struct {
	Pkg   pkgmgr.Provider
	Every time.Duration // default LatestEvery
	Retry time.Duration // default LatestRetry
	Now   func() time.Time

	mu   sync.Mutex
	seen map[string]latestEntry
}

type latestEntry struct {
	evr  string
	next time.Time // when to ask again
}

// Lookup returns the newest EVR of name in repo, "" when unknown. A failed lookup keeps the
// last answer until the retry.
func (l *Latest) Lookup(ctx context.Context, repo, name string) string {
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	key := repo + "|" + name
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]latestEntry{}
	}
	e, ok := l.seen[key]
	if ok && now().Before(e.next) {
		return e.evr
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	vs, err := l.Pkg.Versions(ctx, repo, name)
	if err != nil {
		e.next = now().Add(orDur(l.Retry, LatestRetry))
		l.seen[key] = e
		return e.evr
	}
	if len(vs) == 0 {
		// the repository answered without the package (not published yet): an answer, not a
		// failure, so it is asked again with the others rather than every retry
		e = latestEntry{next: now().Add(orDur(l.Every, LatestEvery))}
		l.seen[key] = e
		return ""
	}
	newest := vs[0]
	for _, v := range vs[1:] {
		if pkgmgr.Vercmp(v.EVR(), newest.EVR()) > 0 {
			newest = v
		}
	}
	e = latestEntry{evr: newest.EVR(), next: now().Add(orDur(l.Every, LatestEvery))}
	l.seen[key] = e
	return e.evr
}

func orDur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
