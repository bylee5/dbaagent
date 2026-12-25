package winupdate

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

func zipWith(t *testing.T, name string, exe []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create(name + "/dba-agent.exe")
	w.Write(exe)
	w, _ = z.Create(name + "/install-dba-agent.ps1")
	w.Write([]byte("# script"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// repo serves windows/dba-agent1/ with one zip (sha256 of want when tamper).
func repo(t *testing.T, version string, exe []byte, tamper bool) string {
	name := "dba-agent-" + version + "-x86_64"
	z := zipWith(t, name, exe)
	sum := sha256.Sum256(z)
	if tamper {
		sum = sha256.Sum256(append(z, 'x'))
	}
	files := map[string][]byte{
		"/" + Dir + "/LATEST":           []byte(version + "\n"),
		"/" + Dir + "/SHA256SUMS":       []byte(hex.EncodeToString(sum[:]) + "  " + name + ".zip\n"),
		"/" + Dir + "/" + name + ".zip": z,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestUpdateAndResume(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dba-agent.exe")
	os.WriteFile(exe, []byte("old exe"), 0o755)
	state := filepath.Join(dir, "state")
	os.MkdirAll(state, 0o700)
	exited := 0
	h := Update{RepoBaseURL: repo(t, "1.3.0", []byte("new exe"), false), StateDir: state, Running: "1.2.0", Exe: exe,
		Exit: func() { exited++ }}
	var saved json.RawMessage
	ctx := jobrunner.WithCheckpoint(context.Background(), func(b json.RawMessage) error { saved = b; return nil })
	j := api.Job{ID: "j-1", Type: "agent_update"}
	p := func(string, float64) {}
	if err := h.Precheck(ctx, j, p); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Run(ctx, j, p); err != jobrunner.ErrHandoff || exited != 1 {
		t.Fatalf("run: %v exited %d", err, exited)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new exe" {
		t.Fatalf("exe %q", b)
	}
	if b, _ := os.ReadFile(exe + ".old"); string(b) != "old exe" {
		t.Fatalf("old %q", b)
	}
	// the new process
	h.Running = "1.3.0"
	out, err := h.Resume(context.Background(), j, saved, p)
	if err != nil {
		t.Fatal(err)
	}
	var res Result
	json.Unmarshal(out, &res)
	if res.From != "1.2.0" || res.To != "1.3.0" || !res.Changed {
		t.Fatalf("result %s", out)
	}
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Fatal(".old left")
	}
	if _, err := os.Stat(markerPath(state)); !os.IsNotExist(err) {
		t.Fatal("marker left")
	}
	// same version: nothing to do
	if out, err := (Update{RepoBaseURL: h.RepoBaseURL, StateDir: state, Running: "1.3.0", Exe: exe}).Run(ctx, j, p); err != nil || !strings.Contains(string(out), `"changed":false`) {
		t.Fatalf("same version: %s %v", out, err)
	}
}

func TestRefusals(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dba-agent.exe")
	os.WriteFile(exe, []byte("old exe"), 0o755)
	ctx := jobrunner.WithCheckpoint(context.Background(), func(json.RawMessage) error { return nil })
	p := func(string, float64) {}
	j := api.Job{ID: "j-1"}
	bad := Update{RepoBaseURL: repo(t, "1.3.0", []byte("new"), true), StateDir: dir, Running: "1.2.0", Exe: exe, Exit: func() {}}
	if _, err := bad.Run(ctx, j, p); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered zip: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old exe" {
		t.Fatal("exe replaced by a tampered zip")
	}
	older := Update{RepoBaseURL: repo(t, "1.1.0", []byte("new"), false), StateDir: dir, Running: "1.2.0", Exe: exe}
	if err := older.Precheck(ctx, j, p); err == nil || !strings.Contains(err.Error(), "allow_downgrade") {
		t.Fatalf("downgrade: %v", err)
	}
	if err := (Update{RepoBaseURL: "http://repo.example", Running: "1", Exe: exe}).Precheck(ctx, j, p); err == nil {
		t.Fatal("http repo accepted")
	}
}

func TestGuardRollsBack(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dba-agent.exe")
	os.WriteFile(exe, []byte("new exe"), 0o755)
	os.WriteFile(exe+".old", []byte("old exe"), 0o755)
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	if err := writeMarker(dir, marker{Job: "j-1", From: "1.2.0", To: "1.3.0", Exe: exe, Deadline: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{}, 1)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	Guard(context.Background(), dir, "1.3.0", func() time.Time { return now }, func() { exited <- struct{}{} }, log)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("no rollback after the deadline")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old exe" {
		t.Fatalf("exe %q after rollback", b)
	}
	// the old exe starts: Guard leaves it alone, Resume reports the failure
	Guard(context.Background(), dir, "1.2.0", func() time.Time { return now }, func() { t.Fatal("exit") }, log)
	raw, _ := json.Marshal(state{From: "1.2.0", To: "1.3.0"})
	_, err := (Update{StateDir: dir, Running: "1.2.0"}).Resume(context.Background(), api.Job{}, raw, func(string, float64) {})
	if err == nil || !strings.Contains(err.Error(), "rolled back to 1.2.0") {
		t.Fatalf("resume after rollback: %v", err)
	}
}

func TestGuardTooManyStarts(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dba-agent.exe")
	os.WriteFile(exe, []byte("new exe"), 0o755)
	os.WriteFile(exe+".old", []byte("old exe"), 0o755)
	now := time.Now()
	writeMarker(dir, marker{From: "1.2.0", To: "1.3.0", Exe: exe, Deadline: now.Add(time.Hour), Starts: maxStarts})
	exited := false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	Guard(ctx, dir, "1.3.0", time.Now, func() { exited = true }, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if !exited {
		t.Fatal("no rollback after too many starts")
	}
}
