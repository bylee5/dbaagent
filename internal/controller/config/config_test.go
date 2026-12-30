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

func TestSummaryValidate(t *testing.T) {
	base := Default()
	base.ServerNames = []string{"ctl"}
	base.Store.Type = "memory"
	base.Log.ClickHouseURL = "https://clickhouse:8443"
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	if s := base.Log.Summary; s.On() || base.Log.AuthFail.Enabled || s.Model != "claude-opus-5-5" || s.Effort != "medium" || s.MaxInput != 64<<10 ||
		s.PerHost.D().Minutes() != 10 || s.Window.D().Minutes() != 30 || s.MinSeverity != "warning" {
		t.Fatalf("defaults %+v", s)
	}
	off := false
	for name, mod := range map[string]func(*Config){
		"model":              func(c *Config) { c.Log.Summary.Model = "gpt-5" },
		"effort":             func(c *Config) { c.Log.Summary.Effort = "huge" },
		"min severity":       func(c *Config) { c.Log.Summary.MinSeverity = "info" },
		"input":              func(c *Config) { c.Log.Summary.MaxInput = 2 << 20 },
		"api url":            func(c *Config) { c.Log.Summary.APIURL = "http://api.example.com" },
		"slack socket alone": func(c *Config) { c.Slack.SocketMode = true },
		"slack both": func(c *Config) {
			c.Slack.WebhooksFile, c.Slack.BotChannels = "/etc/x.yaml", map[string]string{"default": "C1"}
		},
	} {
		c := base
		mod(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := base
	c.Log.Summary.Enabled, c.Log.Summary.APIURL = &off, "http://127.0.0.1:9"
	if err := c.Validate(); err != nil || c.Log.Summary.On() {
		t.Fatalf("off: %v", err)
	}
}
