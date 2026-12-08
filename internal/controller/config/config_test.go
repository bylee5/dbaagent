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
}
