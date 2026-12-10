package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// TestDemo writes a static, clickable copy of the web UI (docs/webui.md) filled with the
// screenshot test's sample fleet: every page the admin can reach by links, as served, with
// app.js kept. testdata/demo.js stands in for the controller in the browser: links and
// filters go to the saved pages, API reads come from recorded answers, and writes do nothing.
//
//	DBA_DEMO_OUT=/path/to/dir go test ./test/e2e/ -run Demo
func TestDemo(t *testing.T) {
	out := os.Getenv("DBA_DEMO_OUT")
	if out == "" {
		t.Skip("DBA_DEMO_OUT not set")
	}
	e := startController(t)
	base := e.startWeb(t)
	seedScreens(t, e)
	w := e.newWebClient(t, base)
	u, _ := url.Parse(base)
	w.c.Jar.SetCookies(u, []*http.Cookie{{Name: "dba_session", Value: webSessionFor(t, e, "alice"), Path: "/"}})

	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	seeds := []string{"/servers", "/servers?problem=offline&problem=backup&problem=cert&problem=exporter&problem=job",
		"/servers?group=env", "/jobs", "/backups", "/audit", "/policies", "/policies?new_schedule=1",
		"/config?host=db-prod-01&engine=mysql", "/config?host=db-prod-01&engine=mysql&view=diff"}
	for _, typ := range []string{"update", "tool_update", "agent_update", "backup", "install", "restore", "restore_test"} {
		seeds = append(seeds, "/jobs/new?type="+typ)
	}
	seeds = append(seeds, "/jobs/new?type=update&host=db-prod-01", "/jobs/new?type=tool_update&host=db-prod-02",
		"/jobs/new?type=restore_test&source=db-prod-01&backup=20261210T180000Z-a1")

	reHref := regexp.MustCompile(`href="(/[^"#]*)`)
	reCSS := regexp.MustCompile(`/static/app\.css\?v=[^"]*`)
	reJS := regexp.MustCompile(`<script src="/static/app\.js\?v=[^"]*"></script>`)
	reTitle := regexp.MustCompile(`</title>`)
	pages := map[string]string{} // normalized path → file
	order := []string{}
	queue := append([]string{}, seeds...)
	perPath := map[string]int{}
	for len(queue) > 0 && len(order) < 220 {
		p := demoNorm(queue[0])
		queue = queue[1:]
		if _, done := pages[p]; done || skipDemo(p) {
			continue
		}
		pu, _ := url.Parse(p)
		if perPath[pu.Path] >= 25 {
			continue
		}
		perPath[pu.Path]++
		w.get(p)
		if w.code != http.StatusOK || !strings.Contains(w.body, "<html") {
			t.Logf("skip %s: %d", p, w.code)
			pages[p] = ""
			continue
		}
		final := demoNorm(w.at)
		file := demoFile(final)
		pages[p] = file
		if final != p {
			if _, ok := pages[final]; ok {
				continue
			}
			pages[final] = file
		}
		order = append(order, final)
		for _, m := range reHref.FindAllStringSubmatch(w.body, -1) {
			queue = append(queue, html.UnescapeString(m[1]))
		}
		body := reCSS.ReplaceAllString(w.body, "app.css")
		body = reJS.ReplaceAllString(body, `<script src="demo-data.js"></script><script src="demo.js"></script><script src="app.js"></script>`)
		body = reTitle.ReplaceAllLiteralString(body, `</title>`+"\n"+`<meta name="claude:search" content="dba-agent 웹 UI 데모: MySQL·MongoDB 서버, Job, 백업, 설정 이력, 정책을 관리하는 운영 콘솔을 시안 데이터로 눌러 볼 수 있다. 필터, 여러 대 선택, 새 Job 확인 창이 실제처럼 동작하지만 아무것도 실행하지 않는다.">`+"\n"+`<meta name="demo-path" content="`+html.EscapeString(final)+`">`)
		if err := os.WriteFile(filepath.Join(out, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{}
	for k, v := range pages {
		if v != "" {
			files[k] = v
		}
	}

	// recorded API answers the pages ask for
	rec := map[string]json.RawMessage{}
	for _, h := range []string{"db-prod-01", "db-prod-02", "db-stg-01", "db-stg-restore", "db-dev-01", "app-dev-02"} {
		p := "/api/v1/backups?host=" + h + "&status=ok&limit=50"
		w.get(p)
		if w.code == http.StatusOK {
			rec[p] = json.RawMessage(w.body)
		}
	}
	versions := demoVersions()

	data, _ := json.Marshal(map[string]any{"pages": files, "api": rec, "versions": versions})
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(out, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("demo-data.js", []byte("window.DEMO="+string(data)+";\n"))
	css, err := os.ReadFile("../../internal/controller/web/static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	write("app.css", css)
	js, err := os.ReadFile("../../internal/controller/web/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := regexp.MustCompile(`location\.href = ([^;]+);`).ReplaceAllString(string(js), "demoGo($1);")
	src = strings.ReplaceAll(src, "new URL(location.href)", "new URL(demoSelf(), location.origin)")
	src = strings.ReplaceAll(src, "location.pathname + location.search", "demoSelf()")
	write("app.js", []byte(src))
	shim, err := os.ReadFile("testdata/demo.js")
	if err != nil {
		t.Fatal(err)
	}
	write("demo.js", shim)
	sort.Strings(order)
	t.Logf("%d pages in %s", len(order), out)
}

func skipDemo(p string) bool {
	for _, s := range []string{"/static/", "/api/", "/auth/", "/enroll", "/policies/cron"} {
		if strings.HasPrefix(p, s) {
			return true
		}
	}
	return false
}

// demoNorm sorts the query so a link and a filter form name the same page.
func demoNorm(p string) string {
	u, err := url.Parse(p)
	if err != nil {
		return p
	}
	q := u.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string{}, q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	if u.Path == "" {
		u.Path = "/"
	}
	if len(parts) == 0 {
		return u.Path
	}
	return u.Path + "?" + strings.Join(parts, "&")
}

func demoFile(p string) string {
	if p == "/servers" {
		return "index.html"
	}
	name := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(p), "-"), "-")
	if len(name) > 40 {
		name = name[:40]
	}
	sum := sha256.Sum256([]byte(p))
	return name + "-" + hex.EncodeToString(sum[:3]) + ".html"
}

// demoVersions is what a pkg_versions job would answer per repository in the sample fleet.
func demoVersions() map[string]api.PkgVersionsResult {
	evr := func(v string) string { return "2:" + v + "-1.DBA.amzn2023" }
	list := func(repo, name, installed string, vs ...string) api.PkgVersionsResult {
		r := api.PkgVersionsResult{Repo: repo, Name: name, Installed: evr(installed)}
		for _, v := range vs {
			r.Versions = append(r.Versions, api.PkgVersion{EVR: evr(v), Arch: "x86_64"})
		}
		return r
	}
	ok := func(v string) *api.BackupCompat { return &api.BackupCompat{OK: true, Tool: "2:" + v + "-1.DBA"} }
	my := list("mysql84", "mysql", "8.4.4", "8.4.3", "8.4.4", "8.4.5", "8.4.6")
	for i := range my.Versions[:3] {
		my.Versions[i].Backup = ok([]string{"8.4.3", "8.4.4", "8.4.5"}[i])
	}
	my.Versions[3].Backup = &api.BackupCompat{Need: "mysql-shell >= 8.4.6 from mysqlsh", Reason: "no mysql-shell build for 8.4.6"}
	mg := list("mongodb80", "mongodb", "8.0.4", "8.0.3", "8.0.4")
	for i := range mg.Versions {
		mg.Versions[i].Backup = &api.BackupCompat{OK: true, Tool: "mongodb-tools"}
	}
	out := map[string]api.PkgVersionsResult{
		"mysql84":          my,
		"mongodb80":        mg,
		"mysqlsh":          list("mysqlsh", "mysql-shell", "9.1.0", "8.4.4", "8.4.5", "9.0.1", "9.1.0"),
		"mongodb-tools100": list("mongodb-tools100", "mongodb-tools", "100.10.0", "100.10.0", "100.12.2", "100.14.0"),
		"mongosh2":         list("mongosh2", "mongosh", "2.3.1", "2.3.1", "2.4.2", "2.5.0"),
	}
	out[catalog.AgentRepo] = list(catalog.AgentRepo, catalog.AgentPackage, "0.1.1", "0.1.0", "0.1.1", "0.1.2")
	return out
}
