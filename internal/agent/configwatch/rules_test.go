package configwatch

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// TestFileRules: a file the policy turns off is neither watched nor copied by a manual file
// backup, yet still offered as a candidate (docs/conf-backup-redesign.md 5.5).
func TestFileRules(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dir := filepath.Dir(f.path)
	env := filepath.Join(dir, "mysqld-exporter.env")
	gone := filepath.Join(dir, "node-exporter.env")
	writeFile(t, env, "OPTS=--a\n")
	f.w.Targets = func(context.Context) []File {
		return []File{{Package: "mysqld-exporter", Path: env, Format: catalog.FormatEnv},
			{Package: "node-exporter", Path: gone, Format: catalog.FormatEnv}}
	}
	pol := api.ConfPolicy{Enabled: true, Files: []api.ConfFileRule{{Path: env, Off: true}}}
	f.w.Policy = func() api.ConfPolicy { return pol }
	f.write(t, "[mysqld]\nport=3306\n")

	f.w.CheckAll(ctx)
	if len(f.reports) != 1 || f.reports[0].Engine != api.EngineMySQL {
		t.Fatalf("reports %+v", f.reports)
	}
	cs, err := f.w.Snapshots(ctx, nil, api.ConfManual, "cb-1")
	if err != nil || len(cs) != 1 || cs[0].File.Engine != api.EngineMySQL {
		t.Fatalf("snapshots %+v %v", cs, err)
	}
	cands := f.w.Candidates(ctx)
	if len(cands) != 3 || cands[1].Path != env || cands[1].Missing || cands[2].Path != gone || !cands[2].Missing ||
		cands[0].Engine != api.EngineMySQL || cands[0].Format != catalog.FormatINI {
		t.Fatalf("candidates %+v", cands)
	}

	// on again: the next check copies it
	pol.Files = nil
	f.w.CheckAll(ctx)
	if last := f.reports[len(f.reports)-1]; last.Path != env || last.Change != api.ConfigInitial {
		t.Fatalf("reports %+v", f.reports)
	}
}
