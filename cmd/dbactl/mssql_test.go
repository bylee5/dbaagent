package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestMSSQLPatchSeveral: several hosts are all checked first, then patched one after the other,
// and a failure stops the rest (docs/mssql-patch.md 5.3).
func TestMSSQLPatchSeveral(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	var mu sync.Mutex
	var calls []string
	bad := map[string]bool{}    // hosts whose plan fails
	failed := map[string]bool{} // hosts whose patch job fails
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/mssql/patches", func(w http.ResponseWriter, r *http.Request) {
		var req api.MSSQLPatchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		dry := r.URL.Query().Get("dry_run") != ""
		calls = append(calls, map[bool]string{true: "plan ", false: "create "}[dry]+req.Hostname+" "+req.Confirm)
		pl := api.MSSQLPatchPlan{OK: !bad[req.Hostname], Checks: []api.RestoreCheck{{Name: "patch", Level: "ok", Message: req.KB}}}
		if !pl.OK {
			pl.Checks = append(pl.Checks, api.RestoreCheck{Name: "reboot", Level: "error", Message: "restart first"})
		}
		if !dry {
			pl.Jobs = []api.Job{{ID: "j-" + req.Hostname, Type: "mssql_patch", Hostname: req.Hostname}}
		}
		_ = json.NewEncoder(w).Encode(pl)
	})
	mux.HandleFunc("GET /v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		host := strings.TrimPrefix(r.PathValue("id"), "j-")
		mu.Lock()
		calls = append(calls, "wait "+host)
		st := api.JobSucceeded
		if failed[host] {
			st = api.JobFailed
		}
		mu.Unlock()
		res, _ := json.Marshal(api.MSSQLPatchResult{KB: "KB5000002", From: "16.0.1000.6", To: "16.0.1140.6"})
		_ = json.NewEncoder(w).Encode(api.JobDetail{Job: api.Job{ID: r.PathValue("id"), Type: "mssql_patch", Hostname: host, State: st, Result: res}})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	old := socketPath
	socketPath = sock
	t.Cleanup(func() { socketPath = old })

	run := func(args ...string) error {
		mu.Lock()
		calls = nil
		mu.Unlock()
		c := mssqlPatchCmd()
		c.SetArgs(args)
		c.SilenceUsage, c.SilenceErrors = true, true
		return c.Execute()
	}
	got := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(calls, "; ")
	}

	if err := run("win-1", "win-2", "--kb", "KB5000002", "--confirm", "win-2"); err != nil {
		t.Fatal(err)
	}
	if want := "plan win-1 ; plan win-2 win-2; create win-1 ; wait win-1; create win-2 win-2; wait win-2"; got() != want {
		t.Fatalf("got  %s\nwant %s", got(), want)
	}

	bad["win-2"] = true
	if err := run("win-1", "win-2", "--kb", "KB5000002"); err == nil || got() != "plan win-1 ; plan win-2 " {
		t.Fatalf("a failing plan: %v; %s", err, got())
	}
	bad["win-2"] = false

	failed["win-1"] = true
	if err := run("win-1", "win-2", "--kb", "KB5000002"); err == nil || !strings.Contains(err.Error(), "win-1 ended FAILED") || strings.Contains(got(), "create win-2") {
		t.Fatalf("a failing patch: %v; %s", err, got())
	}

	// one host without --wait: created, not waited for
	failed["win-1"] = false
	if err := run("win-1", "--kb", "KB5000002"); err != nil || got() != "plan win-1 ; create win-1 " {
		t.Fatalf("one host: %v; %s", err, got())
	}
}

// TestMSSQLInstallCmd: plan first, then create; a failing plan creates nothing.
func TestMSSQLInstallCmd(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	var mu sync.Mutex
	var calls []string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/mssql/installs", func(w http.ResponseWriter, r *http.Request) {
		var req api.MSSQLInstallRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		dry := r.URL.Query().Get("dry_run") != ""
		calls = append(calls, fmt.Sprintf("%v %s %s %s %d %s %s", dry, req.Hostname, req.Edition, req.Instance, req.Port, req.Patch, req.Confirm))
		pl := api.MSSQLInstallPlan{OK: req.Edition == "standard", Checks: []api.RestoreCheck{{Name: "media", Level: "ok", Message: "x"}}}
		if !dry {
			pl.Job = &api.Job{ID: "j-1", Type: "mssql_install", Hostname: req.Hostname}
		}
		_ = json.NewEncoder(w).Encode(pl)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	old := socketPath
	socketPath = sock
	t.Cleanup(func() { socketPath = old })
	run := func(args ...string) error {
		mu.Lock()
		calls = nil
		mu.Unlock()
		c := mssqlInstallCmd()
		c.SetArgs(args)
		c.SilenceUsage, c.SilenceErrors = true, true
		return c.Execute()
	}
	if err := run("win-1", "--edition", "standard", "--instance", "PROD01", "--port", "14330", "--patch", "gdr", "--confirm", "win-1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, "; "); got != "true win-1 standard PROD01 14330 gdr win-1; false win-1 standard PROD01 14330 gdr win-1" {
		t.Fatal(got)
	}
	if err := run("win-1", "--edition", "developer"); err == nil || len(calls) != 1 {
		t.Fatalf("a failing plan: %v %v", err, calls)
	}
	if err := run("win-1"); err == nil {
		t.Fatal("no --edition")
	}
}
