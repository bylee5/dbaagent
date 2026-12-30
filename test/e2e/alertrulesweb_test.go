package e2e

import (
	"testing"

	"github.com/chromedp/chromedp"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestAlertRulesWeb changes alert rules in a real browser (docs/webui.md 6.17): turning a kind
// off in prod asks first, a grouping time is saved at once, and 기본값으로 removes the rule.
func TestAlertRulesWeb(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	e := startController(t)
	base := e.startWeb(t)
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvProd, Role: api.RoleOperator}); err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, e, "alice", "alertrules")
	rule := func() *api.AlertRule {
		rs, err := e.store.ListAlertRules(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rs {
			if r.Env == "prod" && r.Kind == "agent.offline" {
				return &r
			}
		}
		return nil
	}
	const row = `document.querySelector('[data-rule="agent.offline"]')`
	click := func(js string) { b.eval(`(() => { ` + js + `; return '' })()`) }

	b.do(chromedp.Navigate(base + "/alerts/rules?env=prod"))
	b.until("page", row+` && document.readyState === 'complete'`)
	b.shoot("rules")
	click(row + `.querySelector('[data-rule-on]').click()`)
	b.until("asks", `document.querySelector('#confirm-dialog').open`)
	b.shoot("confirm")
	click(`document.querySelector('#confirm-dialog button[value=cancel]').click()`)
	b.until("back: still on", row+`.querySelector('[data-rule-on]').checked`)
	if rule() != nil {
		t.Fatal("saved without the confirmation")
	}
	click(row + `.querySelector('[data-rule-on]').click()`)
	b.until("asks again", `document.querySelector('#confirm-dialog').open`)
	click(`document.querySelector('#confirm-dialog [data-c-go]').click()`)
	b.until("saved off", row+`.querySelector('[data-rule-reset]') && !`+row+`.querySelector('[data-rule-on]').checked`)
	if r := rule(); r == nil || r.Enabled || r.UpdatedBy != "alice" {
		t.Fatalf("off: %+v", r)
	}
	click(`const s = ` + row + `.querySelector('[data-rule-repeat]'); s.value = '604800'; s.dispatchEvent(new Event('change', {bubbles: true}))`)
	b.until("saved a week", `document.readyState === 'complete' && `+row+`.querySelector('option[value="604800"]').defaultSelected`)
	if r := rule(); r == nil || r.Enabled || r.RepeatSec == nil || *r.RepeatSec != 604800 {
		t.Fatalf("a week, still off: %+v", r)
	}
	click(row + `.querySelector('[data-rule-reset]').click()`)
	b.until("reset", row+` && !`+row+`.querySelector('[data-rule-reset]') && `+row+`.querySelector('[data-rule-on]').checked`)
	if r := rule(); r != nil {
		t.Fatalf("reset: %+v", r)
	}
	// a change far down the list comes back to the same place
	const last = `document.querySelector('[data-rule="diag.cap"]')`
	click(last + `.scrollIntoView(); ` + last + `.querySelector('[data-rule-on]').click()`)
	b.until("asks for the last kind", `document.querySelector('#confirm-dialog').open`)
	click(`document.querySelector('#confirm-dialog [data-c-go]').click()`)
	b.until("saved and scrolled back", `document.readyState === 'complete' && `+last+`.querySelector('[data-rule-reset]') && window.scrollY > 300`)
}
