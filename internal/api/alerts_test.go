package api

import "testing"

func TestAlertRuleCheck(t *testing.T) {
	known := func(k string) bool { return k == "replica.lag" }
	n := func(v int) *int { return &v }
	for _, tc := range []struct {
		r  AlertRule
		ok bool
	}{
		{AlertRule{Env: "prod", Kind: "replica.lag", RepeatSec: n(6 * 3600)}, true},
		{AlertRule{Env: "global", Kind: "*", MinSeverity: "warning"}, true},
		{AlertRule{Env: "dev", Kind: "replica.lag", RepeatSec: n(0)}, true},
		{AlertRule{Env: "dev", Kind: "replica.lag", RepeatSec: n(30 * 24 * 3600)}, true},
		{AlertRule{Env: "qa", Kind: "*"}, false},
		{AlertRule{Env: "prod", Kind: "nope.nope"}, false},
		{AlertRule{Env: "prod", Kind: "replica.lag", RepeatSec: n(30)}, false},
		{AlertRule{Env: "prod", Kind: "replica.lag", RepeatSec: n(-1)}, false},
		{AlertRule{Env: "prod", Kind: "replica.lag", RepeatSec: n(31 * 24 * 3600)}, false},
		{AlertRule{Env: "prod", Kind: "*", MinSeverity: "debug"}, false},
		{AlertRule{Env: "prod", Kind: "replica.lag", MinSeverity: "warning"}, false},
	} {
		if err := tc.r.Check(known); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.r, err)
		}
	}
	if AlertRuleEnv("") != "global" || AlertRuleEnv(EnvProd) != "prod" {
		t.Error("AlertRuleEnv")
	}
}
