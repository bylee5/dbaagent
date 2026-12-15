package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

func TestConfBackupJob(t *testing.T) {
	dir := t.TempDir()
	srv := s3test.New(t)
	st := srv.Store(t, "b")
	var reports []api.ConfigChange
	managed := true
	w := &configwatch.Watcher{
		Files: []configwatch.File{{Engine: api.EngineMySQL, Path: filepath.Join(dir, "my.cnf"), Managed: func() bool { return managed }},
			{Engine: api.EngineMongoDB, Path: filepath.Join(dir, "mongod.conf"), Managed: func() bool { return false }}},
		Bucket:    func(context.Context) (*s3store.Store, error) { return st, nil },
		Env:       api.EnvDev,
		Host:      "db1",
		StateFile: filepath.Join(dir, "state.json"),
		Report:    func(c api.ConfigChange) { reports = append(reports, c) },
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := os.WriteFile(filepath.Join(dir, "my.cnf"), []byte("[mysqld]\nport=3306\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prog := func(string, float64) {}
	job := api.Job{ID: "j-1", Type: "conf_backup", Params: json.RawMessage(`{"set_id":"cb-1","note":"n"}`)}
	raw, err := confBackupJob{w: w}.Run(context.Background(), job, prog)
	var res api.ConfBackupResult
	if err != nil || json.Unmarshal(raw, &res) != nil || len(res.Copies) != 1 || res.Copies[0].SetID != "cb-1" {
		t.Fatalf("%s %v", raw, err)
	}
	if len(reports) != 1 || reports[0].Kind != api.ConfManual || reports[0].SetID != "cb-1" {
		t.Fatalf("reports %+v", reports)
	}
	if _, err := (confBackupJob{}).Run(context.Background(), job, prog); err == nil || !strings.Contains(err.Error(), "no backup bucket") {
		t.Fatalf("no bucket: %v", err)
	}
	managed = false
	if _, err := (confBackupJob{w: w}).Run(context.Background(), job, prog); err == nil || !strings.Contains(err.Error(), "no configuration file") {
		t.Fatalf("nothing to copy: %v", err)
	}
	job.Params = json.RawMessage(`{}`)
	if _, err := (confBackupJob{w: w}).Run(context.Background(), job, prog); err == nil {
		t.Fatal("no set id")
	}
}
