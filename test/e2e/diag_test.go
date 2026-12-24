package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/diag"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// fakeMySQL writes a few MySQL capture files in the pt-stalk layout.
type fakeMySQL struct{}

func (fakeMySQL) Values(context.Context, []api.DiagTrigger) (map[string]float64, error) {
	return map[string]float64{"threads_running": 200}, nil
}
func (fakeMySQL) Start(_ context.Context, w *diag.Writer, _ time.Time) {
	w.Append("variables", []byte("max_connections\t151\n"))
}
func (fakeMySQL) Tick(_ context.Context, w *diag.Writer, at time.Time) {
	w.Page("mysqladmin", at, diag.StatusTable([]string{"Questions", "Threads_running"}, map[string]string{"Questions": "100", "Threads_running": "200"}))
	id, q := "7", "SELECT * FROM orders WHERE note = 'needle'"
	w.Page("processlist", at, diag.Vertical([]string{"Id", "User", "Command", "Info"}, [][]*string{{&id, &q, &q, &q}}))
}
func (fakeMySQL) End(context.Context, *diag.Writer, time.Time) {}
func (fakeMySQL) Close()                                       {}

// TestDiag drives a diagnostic capture through a real controller (docs/diag.md 11): the agent's
// capture reaches the metadata database through the mTLS API, and dbactl's client reads it back
// parsed; the manual capture job, policies and the prod rules.
func TestDiag(t *testing.T) {
	e := startController(t)
	e.srv.UseMemoryDiag() // ClickHouse in production (docs/diag.md 6)
	ag := e.enrolledClient(t, "db-n")
	proc := t.TempDir()
	for name, body := range map[string]string{"stat": "cpu  1 0 1 8 0 0 0 0 0 0\n", "meminfo": "MemTotal: 1 kB\n", "loadavg": "0 0 0 1/1 1\n"} {
		if err := os.WriteFile(filepath.Join(proc, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	capt := &diag.Capturer{StateDir: t.TempDir(), OS: diag.OS{Proc: proc, Look: func(string) (string, error) { return "", os.ErrNotExist }},
		Report: func(d api.DiagCapture) {
			if err := ag.PostDiagCapture(e.ctx, d); err != nil {
				t.Errorf("report: %v", err)
			}
		},
		Free: func(string) (uint64, uint64, error) { return 100 << 30, 200 << 30, nil }, Tick: 50 * time.Millisecond}
	eng := &diag.Engine{Name: api.EngineMySQL, Process: "mysqld", Ready: func() bool { return true },
		Connect: func(context.Context) (diag.Conn, error) { return fakeMySQL{}, nil }}

	t.Run("policy", func(t *testing.T) {
		p, err := ag.DiagPolicy(e.ctx, api.EngineMySQL)
		if err != nil || p.Enabled || p.Hostname != "db-n" || len(p.Triggers) == 0 {
			t.Fatalf("agent default %+v %v", p, err)
		}
		p.Enabled, p.Notify = true, api.DiagNotifyOff
		if _, err := e.op.PutDiagPolicy(e.ctx, p); err != nil {
			t.Fatal(err)
		}
		if p, _ := ag.DiagPolicy(e.ctx, api.EngineMySQL); !p.Enabled || p.Builtin {
			t.Fatalf("agent sees %+v", p)
		}
		p.Triggers = append(p.Triggers, api.DiagTrigger{Name: "manual", Source: "status", Var: "x", Op: ">", Cycles: 1})
		if _, err := e.op.PutDiagPolicy(e.ctx, p); status(err) != http.StatusBadRequest {
			t.Fatalf("trigger named manual: %v", err)
		}
	})

	var id string
	t.Run("trigger capture", func(t *testing.T) {
		d, err := capt.TryCapture(e.ctx, diag.Request{Engine: eng, Trigger: "threads_running", Values: map[string]float64{"threads_running": 200},
			RunTime: 300 * time.Millisecond})
		if err != nil || d.Status != api.DiagOK {
			t.Fatalf("%+v %v", d, err)
		}
		id = d.ID
		list, err := e.op.ListDiagCaptures(e.ctx, opclient.DiagFilter{Host: "db-n"})
		if err != nil || len(list) != 1 || list[0].ID != id || list[0].Size != d.Size || list[0].Env != api.EnvDev {
			t.Fatalf("list %+v %v", list, err)
		}
		var buf bytes.Buffer
		if err := e.op.DiagDownload(e.ctx, id, &buf); err != nil || !bytes.Equal(buf.Bytes(), d.Data) {
			t.Fatalf("download %d %v", buf.Len(), err)
		}
		got, _ := e.op.GetDiagCapture(e.ctx, id)
		name := ""
		for _, f := range got.Files {
			if strings.HasSuffix(f.Name, "-processlist") {
				name = f.Name
			}
		}
		buf.Reset()
		if err := e.op.DiagFile(e.ctx, id, name, 1, &buf); err != nil || !strings.Contains(buf.String(), "needle") {
			t.Fatalf("page 1: %v %s", err, buf.String())
		}
		res, err := e.op.SearchDiagCapture(e.ctx, id, "NEEDLE", "", 0)
		if err != nil || len(res) != 1 || !strings.HasSuffix(res[0].File, "-processlist") {
			t.Fatalf("search %+v %v", res, err)
		}
	})

	t.Run("status file parses", func(t *testing.T) {
		// the mysqladmin file the agent wrote reads back through the operator API
		var buf bytes.Buffer
		got, _ := e.op.GetDiagCapture(e.ctx, id)
		for _, f := range got.Files {
			if strings.HasSuffix(f.Name, "-mysqladmin") {
				if err := e.op.DiagFile(e.ctx, id, f.Name, 0, &buf); err != nil {
					t.Fatal(err)
				}
			}
		}
		s, err := parse.Mysqladmin(&buf)
		if err != nil || len(s.Times) < 2 || s.Get("Threads_running")[0] != 200 {
			t.Fatalf("mysqladmin %v %+v", err, s)
		}
	})

	t.Run("manual capture job", func(t *testing.T) {
		j, err := e.op.CreateDiagCapture(e.ctx, api.DiagCaptureRequest{Hostname: "db-n", Engine: api.EngineMySQL, RunTimeSec: 5, Note: "느린 쿼리 확인"})
		if err != nil {
			t.Fatal(err)
		}
		// the agent's handler, as the job runner calls it
		h := diag.Job{Cap: capt, Engines: map[string]*diag.Engine{api.EngineMySQL: eng}}
		var p api.DiagCaptureParams
		_ = json.Unmarshal(j.Params, &p)
		p.RunTimeSec = 0
		j.Params, _ = json.Marshal(p)
		capt.Tick = 50 * time.Millisecond
		h.Policies = map[string]*diag.Policy{api.EngineMySQL: {Default: api.DiagPolicy{RunTimeSec: 1}}}
		raw, err := h.Run(e.ctx, j, func(string, float64) {})
		if err != nil {
			t.Fatal(err)
		}
		var res api.DiagCaptureResult
		_ = json.Unmarshal(raw, &res)
		d, err := e.op.GetDiagCapture(e.ctx, res.CaptureID)
		if err != nil || d.Trigger != api.DiagManualTrigger || d.JobID != j.ID || d.Note != "느린 쿼리 확인" {
			t.Fatalf("%+v %v", d, err)
		}
		if _, err := e.op.CreateDiagCapture(e.ctx, api.DiagCaptureRequest{Hostname: "db-n", Engine: "redis"}); status(err) != http.StatusBadRequest {
			t.Fatalf("engine redis: %v", err)
		}
	})

	t.Run("delete", func(t *testing.T) {
		if err := e.op.DeleteDiagCapture(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.op.GetDiagCapture(e.ctx, id); status(err) != http.StatusNotFound {
			t.Fatalf("deleted capture: %v", err)
		}
		if err := e.op.DiagDownload(e.ctx, id, io.Discard); status(err) != http.StatusNotFound {
			t.Fatalf("download deleted: %v", err)
		}
		audit, _ := e.op.ListAudit(e.ctx, opclient.AuditQuery{Action: "diag.delete"})
		if len(audit) != 1 {
			t.Fatalf("audit %+v", audit)
		}
	})
}
