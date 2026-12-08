package config

import "testing"

// The example is installed by the rpm as the live config, so it must load as shipped.
func TestExampleLoads(t *testing.T) {
	c, err := Load("../../../deploy/agent.yaml.example")
	if err != nil {
		t.Fatal(err)
	}
	if c.Env != "prod" || c.StateDir == "" {
		t.Fatalf("unexpected example config: %+v", c)
	}
}
