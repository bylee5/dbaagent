package mssql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// oldDBRe matches the name an in-place restore gives the database it moved aside.
var oldDBRe = regexp.MustCompile(`^(.+)` + OldSuffix + `(\d{14})$`)

// OldDatabases lists the databases in-place restores renamed aside, as restore_cleanup's
// old directories: Path is the database name (docs/windows-mssql.md 5.3).
func OldDatabases(instances []api.Instance) []api.OldDir {
	var out []api.OldDir
	for _, in := range instances {
		if in.Engine != api.EngineMSSQL {
			continue
		}
		for _, d := range in.Databases {
			m := oldDBRe.FindStringSubmatch(d.Name)
			if m == nil {
				continue
			}
			at, err := time.Parse("20060102150405", m[2])
			if err != nil {
				continue
			}
			out = append(out, api.OldDir{Engine: api.EngineMSSQL, Path: d.Name, Bytes: d.SizeMB << 20, MovedAt: at})
		}
	}
	return out
}

// Cleanup is restore_cleanup on a host with SQL Server: it drops the databases an in-place
// restore renamed aside, nothing else, and hands the other paths to Next (data directories).
type Cleanup struct {
	*Engine
	Next jobrunner.Handler
}

func (h Cleanup) split(ctx context.Context, j api.Job) (dbs []api.OldDir, rest api.Job, err error) {
	var p api.RestoreCleanupParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return nil, j, fmt.Errorf("params: %w", err)
	}
	if len(p.Paths) == 0 {
		return nil, j, errors.New("params.paths is empty")
	}
	found := map[string]api.OldDir{}
	if in := h.Detect(ctx); in != nil {
		for _, d := range OldDatabases([]api.Instance{*in}) {
			found[d.Path] = d
		}
	}
	var others []string
	for _, path := range p.Paths {
		if d, ok := found[path]; ok {
			dbs = append(dbs, d)
		} else if oldDBRe.MatchString(path) {
			return nil, j, fmt.Errorf("%s is not a database a restore renamed aside on this server", path)
		} else {
			others = append(others, path)
		}
	}
	rest = j
	if len(others) > 0 {
		rest.Params, _ = json.Marshal(api.RestoreCleanupParams{Paths: others})
	} else {
		rest.Params = nil
	}
	return dbs, rest, nil
}

func (h Cleanup) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	_, rest, err := h.split(ctx, j)
	if err != nil || rest.Params == nil {
		return err
	}
	if h.Next == nil {
		return errors.New("only databases a restore renamed aside can be cleaned up on this host")
	}
	return h.Next.Precheck(ctx, rest, prog)
}

func (h Cleanup) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	dbs, rest, err := h.split(ctx, j)
	if err != nil {
		return nil, err
	}
	var res api.RestoreCleanupResult
	if len(dbs) > 0 {
		db, err := h.Open(ctx, "")
		if err != nil {
			return nil, err
		}
		defer db.Close()
		for i, d := range dbs {
			prog(fmt.Sprintf("dropping database %s (%d/%d)", d.Path, i+1, len(dbs)), float64(i)/float64(len(dbs)+1))
			for _, q := range []string{
				"ALTER DATABASE " + quoteName(d.Path) + " SET SINGLE_USER WITH ROLLBACK IMMEDIATE",
				"DROP DATABASE " + quoteName(d.Path),
			} {
				if _, err := db.ExecContext(ctx, q); err != nil {
					return nil, fmt.Errorf("dropping %s: %w", d.Path, err)
				}
			}
			res.Deleted = append(res.Deleted, d.Path)
			res.Bytes += d.Bytes
		}
	}
	if rest.Params != nil {
		if h.Next == nil {
			return nil, errors.New("only databases a restore renamed aside can be cleaned up on this host")
		}
		out, err := h.Next.Run(ctx, rest, prog)
		if err != nil {
			return nil, err
		}
		var more api.RestoreCleanupResult
		if err := json.Unmarshal(out, &more); err == nil {
			res.Deleted = append(res.Deleted, more.Deleted...)
			res.Bytes += more.Bytes
		}
	}
	return json.Marshal(res)
}

func (h Cleanup) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
