package e2e

import (
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/webauth"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// TestWebUserAdmin covers dbactl web user add/reset/disable/enable/list and audit list.
func TestWebUserAdmin(t *testing.T) {
	e := startController(t)
	me, err := e.op.WhoAmI(e.ctx)
	if err != nil {
		t.Fatal(err)
	}

	// a web account needs a role first
	if _, err := e.op.CreateWebUser(e.ctx, "alice"); !isStatus(err, 400) {
		t.Fatalf("add without role: %v", err)
	}
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	p, err := e.op.CreateWebUser(e.ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if p.User != "alice" || p.TempPassword != "alice" { // the temporary password is the ID (docs/webui.md 4.3)
		t.Fatalf("temp password: %+v", p)
	}
	u, err := e.store.GetWebUser(e.ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := webauth.VerifyPassword(u.PasswordHash, p.TempPassword); !ok || err != nil {
		t.Fatalf("stored hash does not match: %v", err)
	}
	if !u.MustChangePassword || u.CreatedBy != me.User {
		t.Fatalf("stored user: %+v", u)
	}
	if _, err := e.op.CreateWebUser(e.ctx, "alice"); !isStatus(err, 409) {
		t.Fatalf("second add: %v", err)
	}

	p2, err := e.op.ResetWebUser(e.ctx, "alice", true)
	if err != nil {
		t.Fatal(err)
	}
	if p2.TempPassword != "alice" {
		t.Fatalf("reset: temporary password %q, want the ID", p2.TempPassword)
	}
	if u, _ := e.store.GetWebUser(e.ctx, "alice"); !u.MustChangePassword || u.Enrolled() {
		t.Fatalf("after reset --totp: %+v", u)
	}
	if err := e.op.SetWebUserDisabled(e.ctx, "alice", true); err != nil {
		t.Fatal(err)
	}
	us, err := e.op.ListWebUsers(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(us) != 1 || !us[0].Disabled || !us[0].MustChangePassword || us[0].Enrolled {
		t.Fatalf("list: %+v", us)
	}
	if err := e.op.SetWebUserDisabled(e.ctx, "alice", false); err != nil {
		t.Fatal(err)
	}
	if err := e.op.SetWebUserDisabled(e.ctx, "nobody", true); err == nil {
		t.Fatal("disable of a missing account succeeded")
	}

	// audit: newest first, filters and paging
	all, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Target: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	var acts []string
	for _, a := range all {
		acts = append(acts, a.Action)
	}
	if got := strings.Join(acts, ","); !strings.HasPrefix(got, "web.user_enable,web.user_disable,web.user_reset,web.user_add") {
		t.Fatalf("audit actions: %s", got)
	}
	if strings.Contains(string(all[0].Params), "secret") || !strings.Contains(string(all[2].Params), `"totp":true`) {
		t.Fatalf("reset params: %s", all[2].Params)
	}
	one, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Target: "alice", Limit: 1, Before: all[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 || one[0].ID != all[1].ID {
		t.Fatalf("paging: %+v", one)
	}
	adds, err := e.op.ListAudit(e.ctx, opclient.AuditQuery{Action: "web.user_add", Actor: me.User})
	if err != nil {
		t.Fatal(err)
	}
	if len(adds) != 1 || adds[0].Target != "alice" {
		t.Fatalf("action filter: %+v", adds)
	}
}
