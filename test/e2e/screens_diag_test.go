package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// seedDiag stores diagnostic captures for the 진단 screens: the sample bundles of
// internal/diag/parse on db-prod-01 (MySQL) and db-prod-02 (MongoDB), spread over two weeks.
func seedDiag(t *testing.T, e *env) {
	t.Helper()
	ctx, st := e.ctx, e.store
	e.srv.UseMemoryDiag() // ClickHouse in production (docs/diag.md 6)
	now := time.Now().UTC().Truncate(time.Second)
	load := func(file string) ([]byte, []api.DiagFile) {
		data, err := os.ReadFile(filepath.Join("..", "..", "internal", "diag", "parse", "testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		var files []api.DiagFile
		err = parse.ReadBundle(bytes.NewReader(data), parse.DefaultLimits, func(name string, size int64, _ io.Reader) error {
			files = append(files, api.DiagFile{Name: name, Size: size})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return data, files
	}
	myData, myFiles := load("mysql-9.7.4-ptstalk.tar.gz")
	mgData, mgFiles := load("mongodb-9.0.8.tar.gz")
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	put := func(n int, agent, host string, env api.Env, engine, trigger string, v float64, ago time.Duration, data []byte, files []api.DiagFile) string {
		at := now.Add(-ago)
		id := fmt.Sprintf("%s-%06x", at.Format("20060102T150405Z"), 0xa1b2c0+n)
		d := api.DiagCapture{ID: id, Engine: engine, Trigger: trigger, Status: api.DiagOK, StartedAt: at, FinishedAt: at.Add(31 * time.Second),
			AgentID: agent, Hostname: host, Env: env, RecordedAt: at.Add(40 * time.Second)}
		if trigger != api.DiagManualTrigger {
			d.Values = map[string]float64{trigger: v}
		} else {
			d.Note, d.JobID = "배포 전 비교용", "j-diag"
		}
		if data == nil {
			d.Status, d.Message = api.DiagFailed, "묶음 확인 실패: sha256 mismatch"
		} else {
			d.Size, d.SHA256, d.Files = int64(len(data)), sum(data), files
		}
		if err := e.srv.SeedDiagCapture(ctx, d, data); err != nil {
			t.Fatal(err)
		}
		return id
	}
	day := 24 * time.Hour
	for i, c := range []struct {
		trigger string
		v       float64
		ago     time.Duration
	}{{"threads_running", 182, 2 * time.Hour}, {"threads_running", 161, 2*time.Hour + 20*time.Minute}, {api.DiagManualTrigger, 0, 26 * time.Hour},
		{"cpu", 87, 3*day + time.Hour}, {"threads_running", 155, 3*day + 2*time.Hour}, {"replica_lag", 42, 6 * day}, {"cpu", 92, 9 * day}, {"threads_created", 140, 12 * day}} {
		put(i, "agent-01", "db-prod-01", api.EnvProd, api.EngineMySQL, c.trigger, c.v, c.ago, myData, myFiles)
	}
	put(20, "agent-01", "db-prod-01", api.EnvProd, api.EngineMySQL, "cpu", 95, 4*day, nil, nil)
	put(30, "agent-02", "db-prod-02", api.EnvProd, api.EngineMongoDB, "connections_active", 233, 5*time.Hour, mgData, mgFiles)
	p := api.DefaultDiagPolicy(api.EnvProd, "db-prod-01", api.EngineMySQL)
	p.Enabled, p.Builtin, p.UpdatedBy, p.UpdatedAt = true, false, "alice", now.Add(-20*day)
	if err := st.PutDiagPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
}

// diagShotID is the newest capture seedDiag stores on a host, for the detail screens.
func diagShotID(t *testing.T, e *env, host string) string {
	t.Helper()
	list, err := e.op.ListDiagCaptures(e.ctx, opclient.DiagFilter{Host: host, Status: api.DiagOK, Limit: 1})
	if err != nil || len(list) == 0 {
		t.Fatalf("no capture: %v", err)
	}
	return list[0].ID
}
