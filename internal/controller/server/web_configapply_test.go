package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

func TestConfigRules(t *testing.T) {
	var r map[string]webRule
	op := operator{User: "op", Roles: []api.UserRole{{User: "op", Env: api.EnvProd, Role: api.RoleOperator}, {User: "op", Env: api.EnvDev, Role: api.RoleOperator}}}
	if err := json.Unmarshal([]byte(configRules(op)), &r); err != nil {
		t.Fatal(err)
	}
	if x := r["dev|false"]; !x.OK || x.Confirm {
		t.Errorf("dev: %+v", x)
	}
	if x := r["dev|true"]; !x.OK || !x.Confirm {
		t.Errorf("dev restart: %+v", x)
	}
	if x := r["prod|false"]; x.OK || !x.Confirm || x.Role != api.RoleAdmin {
		t.Errorf("prod: %+v", x)
	}
}

func TestConfigApplyPage(t *testing.T) {
	e := newDiagEnv(t)
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateWebUser(context.Background(), store.WebUser{User: "op", PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
		t.Fatal(err)
	}
	c, _ := e.s.testSessionFor(t, "op", "full")
	w := call(h, "GET", "/config/apply?host=db-prod-01&engine=mysql", c, nil)
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("%d %.300s", w.Code, body)
	}
	for _, want := range []string{"data-configapply-page", "mysql-audit", "prod|true", `name="set"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q", want)
		}
	}
	// the test agents report unmanaged instances: none is offered
	if strings.Contains(body, `<option value="db-prod-01"`) || !strings.Contains(body, "agent가 관리하는 엔진이 있는 서버가 없습니다") {
		t.Fatal("unmanaged instance offered")
	}
	w = call(h, "GET", "/servers/db-prod-01", c, nil)
	if !strings.Contains(w.Body.String(), `/config/apply?host=db-prod-01`) {
		t.Fatal("no link on the server page")
	}
}

func TestMasksPage(t *testing.T) {
	e := newDiagEnv(t)
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, u := range []string{"op", "admin"} {
		if err := e.st.CreateWebUser(ctx, store.WebUser{User: u, PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
			t.Fatal(err)
		}
	}
	set := api.MaskSet{Name: "pii", Engine: api.EngineMSSQL, Note: "members", UpdatedBy: "admin", UpdatedAt: e.clock, Rules: []api.MaskRule{
		{DB: "app", Table: "dbo.users", Column: "email", Method: api.MaskEmail},
		{DB: "app", Table: "users", Column: "name", Method: api.MaskFixed, Value: "회원"}}}
	if err := e.st.PutMaskSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	get := func(user, path string) string {
		t.Helper()
		c, _ := e.s.testSessionFor(t, user, "full")
		w := call(h, "GET", path, c, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d", user, path, w.Code)
		}
		return w.Body.String()
	}
	b := get("admin", "/masks?name=pii")
	for _, want := range []string{`href="/masks?name=pii"`, "app.dbo.users.email=email\napp.users.name=fixed:회원", "data-mask-save", "data-mask-delete", `value="mssql" selected`} {
		if !strings.Contains(b, want) {
			t.Fatalf("admin: no %q", want)
		}
	}
	b = get("op", "/masks?name=pii")
	if !strings.Contains(b, "<fieldset class=\"stack\" disabled") || strings.Contains(b, "data-mask-save") {
		t.Fatal("op can edit")
	}
	if b := get("admin", "/masks?new=1"); !strings.Contains(b, "새 묶음") || !strings.Contains(b, `name="name" value="" maxlength="64"`) {
		t.Fatal("new form")
	}
	if b := get("admin", "/restore"); !strings.Contains(b, `href="/masks"`) {
		t.Fatal("no link on the restore page")
	}
}

// TestConfigRolloutReview: the config apply page sends several servers to the rollout review
// page with the values (docs/config-apply.md 10.1), which keeps them in the request.
func TestConfigRolloutReview(t *testing.T) {
	e := newDiagEnv(t)
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateWebUser(context.Background(), store.WebUser{User: "op", PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
		t.Fatal(err)
	}
	c, _ := e.s.testSessionFor(t, "op", "full")
	w := call(h, "GET", "/packages/mysql/review?a=config&h=db-prod-01&s=long_query_time%3D2&s=slow_query_log%3DON&restart=1", c, nil)
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("%d %.300s", w.Code, body)
	}
	for _, want := range []string{"data-settings", "<li>long_query_time = 2</li><li>slow_query_log = ON</li>", "서버마다 재시작",
		`href="/config/apply?engine=mysql&amp;host=db-prod-01"`, `&#34;settings&#34;:{&#34;long_query_time&#34;:&#34;2&#34;`, `&#34;restart&#34;:true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q in %.2000s", want, body)
		}
	}
	if w := call(h, "GET", "/config/apply?host=db-prod-01&engine=mysql", c, nil); !strings.Contains(w.Body.String(), "data-more-hosts") {
		t.Fatal("no rollout picker on the config apply page")
	}
}
