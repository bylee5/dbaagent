//go:build windows

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWindowsExample: the Windows package's agent.yaml.example, filled as
// install-dba-agent.ps1 fills it, loads.
func TestWindowsExample(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "packaging", "windows", "agent.yaml.example"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for k, v := range map[string]string{"controller_url": "https://ctl.example:8443", "env": "dev", "hostname": "win-db-01",
		"ca_fingerprint": strings.Repeat("ab", 32), "bootstrap_token": "tok-1"} {
		i := strings.Index(s, "\n"+k+":")
		j := strings.Index(s[i+1:], "#")
		s = s[:i+1] + k + ": '" + v + "' " + s[i+1+j:]
	}
	p := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != `C:\ProgramData\dba-agent\state` || c.Env != "dev" || c.MSSQL.LogEveryOr(0).Minutes() != 5 {
		t.Fatalf("%+v", c)
	}
}
