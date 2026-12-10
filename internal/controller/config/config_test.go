package config

import "testing"

// The example is installed by the rpm as the live config, so it must load as shipped.
func TestExampleLoads(t *testing.T) {
	c, err := Load("../../../deploy/controller.yaml.example")
	if err != nil {
		t.Fatal(err)
	}
	if c.Store.Type != "mysql" || c.MasterKeyFile == "" || len(c.Admins) == 0 {
		t.Fatalf("unexpected example config: %+v", c)
	}
	// Slack stays off until the webhooks file exists: the controller refuses to start otherwise.
	if c.Slack.WebhooksFile != "" {
		t.Fatalf("slack.webhooks_file is set in the example: %q", c.Slack.WebhooksFile)
	}
	// Likewise the Prometheus listener needs its token file first.
	if c.Prometheus.Listen != "" {
		t.Fatalf("prometheus.listen is set in the example: %q", c.Prometheus.Listen)
	}
}

func TestWebValidate(t *testing.T) {
	base := Default()
	base.ServerNames = []string{"ctl"}
	base.Store.Type = "memory"
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*Config){
		"cert without key": func(c *Config) { c.Web.CertFile = "/x.crt" },
		"idle > max":       func(c *Config) { c.Web.SessionIdle = c.Web.SessionMax + 1 },
		"bad proxy":        func(c *Config) { c.Web.TrustedProxies = []string{"lb.internal"} },
	} {
		c := base
		c.Web.Listen = ":8444"
		mod(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := base
	c.Web.Listen = ":8444"
	c.Web.TrustedProxies = []string{"10.0.0.0/8", "192.0.2.1"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if n := c.Web.Names(c.ServerNames); len(n) != 1 || n[0] != "ctl" {
		t.Fatalf("names fallback: %v", n)
	}
}
