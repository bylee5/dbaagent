package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestDiagWebPages renders the 진단 pages for every tab of both sample bundles (docs/diag.md 9).
func TestDiagWebPages(t *testing.T) {
	e := newDiagEnv(t)
	my := sample(t, "mysql-9.7.4-ptstalk.tar.gz", idMy, api.EngineMySQL, "threads_running", e.clock)
	mg := sample(t, "mongodb-9.0.8.tar.gz", idMongo, api.EngineMongoDB, "connections", e.clock.Add(5*time.Minute))
	older := sample(t, "mysql-9.7.4-ptstalk.tar.gz", "20261221T010000Z-cccccc", api.EngineMySQL, "cpu", e.clock.Add(-24*time.Hour))
	for _, c := range []struct {
		a api.Agent
		d api.DiagCapture
	}{{e.prod, older}, {e.prod, my}, {e.dev, mg}} {
		if w := e.asAgent(c.a, "POST", "/v1/agents/"+c.a.ID+"/diag-captures", c.d); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	cookies := map[string]*http.Cookie{}
	for _, u := range []string{"op", "viewer", "admin"} {
		if err := e.st.CreateWebUser(context.Background(), store.WebUser{User: u, PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
			t.Fatal(err)
		}
		cookies[u], _ = e.s.testSessionFor(t, u, "full")
	}
	get := func(user, path string, want ...string) string {
		t.Helper()
		w := call(h, "GET", path, cookies[user], nil)
		body := w.Body.String()
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %.500s", user, path, w.Code, body)
		}
		if i := strings.Index(body, `<p class="err">`); i >= 0 {
			t.Fatalf("%s %s: error shown: %.300s", user, path, body[i:])
		}
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Fatalf("%s %s: no %q", user, path, s)
			}
		}
		return body
	}

	get("op", "/diag", idMy, idMongo, "지금 수집", `href="/diag"`)
	get("op", "/diag?host=db-prod-01", "최근 14일", `class="bar"`)
	get("op", "/diag?engine=mongodb&period=all", idMongo)
	get("op", "/diag?tab=policy", "db-prod-01", "Threads_running &gt; 150 (5회 연속)")
	get("op", "/diag/policy?host=db-prod-01&engine=mysql", "data-diag-policy", `value="threads_running"`)
	get("op", "/diag/policy?host=db-prod-01&engine=mysql", `list="diag-presets"`, `value="row_lock_waits"`, `data-var="Innodb_row_lock_current_waits"`, `list="diag-vars"`)
	get("op", "/diag/policy?host=db-dev-01&engine=mongodb", `value="queue_readers"`, `value="globalLock.currentQueue.readers"`)
	if b := get("viewer", "/diag/policy?host=db-prod-01&engine=mysql"); !strings.Contains(b, "<fieldset disabled") {
		t.Fatal("a prod viewer edits the policy")
	}

	base := "/diag/" + idMy
	b := get("op", base, "threads_running", "내려받기", `rel="prev"`, "mysqladmin", "분석 시스템")
	if strings.Contains(b, "data-diag-delete") {
		t.Fatal("an operator deletes a prod capture")
	}
	get("admin", base, "data-diag-delete")
	get("op", base+"?tab=files&file=2026_12_21_23_03_57-processlist", "원본 내려받기", "Command:", "1 / 10")
	get("op", base+"?tab=files&file=2026_12_21_23_03_57-processlist&page=3", "3 / 10")
	get("op", base+"?tab=files&file=2026_12_21_23_03_57-innodbstatus1", "TRANSACTIONS")
	get("op", base+"?tab=search&q=Threads_running&context=1", "<mark>")
	get("op", base+"?tab=status") // an old link: the files tab
	get("op", "/diag/20261221T010000Z-cccccc", `rel="next"`)

	// a prod viewer sees the record and the file list only
	b = get("viewer", base+"?tab=files&file=2026_12_21_23_03_57-processlist", "operator 이상만", "threads_running")
	if strings.Contains(b, "Command:") || strings.Contains(b, "내려받기") || strings.Contains(b, "data-diag-delete") {
		t.Fatal("a prod viewer sees the capture's content")
	}

	mb := "/diag/" + idMongo
	get("op", mb, "serverstatus")
	get("op", mb+"?tab=search&q=insert", "<mark>")

	if w := call(h, "GET", "/diag/20990101T000000Z-ffffff", cookies["op"], nil); w.Code != 404 {
		t.Fatalf("missing capture: %d", w.Code)
	}
	// the server page's card
	get("op", "/servers/db-prod-01", `id="diag-h"`, idMy, "지금 수집…")
}

// TestDiagWebBundles renders every file of real bundles, e.g. the lab's (docs/diag.md 11, D5):
// DBA_DIAG_BUNDLES=<dir> of dbactl diag download files, named <host>-<engine>-<id>.tar.gz.
func TestDiagWebBundles(t *testing.T) {
	dir := os.Getenv("DBA_DIAG_BUNDLES")
	if dir == "" {
		t.Skip("DBA_DIAG_BUNDLES not set")
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.tar.gz"))
	if len(paths) == 0 {
		t.Fatalf("no bundle in %s", dir)
	}
	e := newDiagEnv(t)
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateWebUser(context.Background(), store.WebUser{User: "admin", PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
		t.Fatal(err)
	}
	cookie, _ := e.s.testSessionFor(t, "admin", "full")
	for i, p := range paths {
		name := strings.TrimSuffix(filepath.Base(p), ".tar.gz")
		engine, a := api.EngineMySQL, e.prod
		if strings.Contains(name, "-mongodb-") {
			engine, a = api.EngineMongoDB, e.dev
		}
		id := name[strings.LastIndex(name, "-"+engine+"-")+len(engine)+2:]
		d := bundleCapture(t, p, id, engine, "manual", e.clock.Add(-time.Duration(i)*time.Minute))
		if w := e.asAgent(a, "POST", "/v1/agents/"+a.ID+"/diag-captures", d); w.Code != 200 {
			t.Fatalf("%s: %s", name, w.Body.String())
		}
		get := func(path string) string {
			t.Helper()
			w := call(h, "GET", path, cookie, nil)
			body := w.Body.String()
			if w.Code != 200 {
				t.Fatalf("%s: %d %.500s", path, w.Code, body)
			}
			if i := strings.Index(body, `<p class="err">`); i >= 0 {
				t.Errorf("%s: error shown: %.300s", path, body[i:])
			}
			return body
		}
		base := "/diag/" + id
		get(base + "?tab=search&q=a")
		for _, f := range d.Files {
			get(base + "?tab=files&file=" + f.Name)
		}
		t.Logf("%s: %d files, %d bytes rendered", name, len(d.Files), d.Size)
	}
}
