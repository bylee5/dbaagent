package pkgjobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestDatadogConfigure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "datadog-agent", "datadog.yaml")
	asked := ""
	d := Datadog{Path: path, Fetch: func(_ context.Context, job string) (api.DatadogConfig, error) {
		asked = job
		return api.DatadogConfig{APIKey: "0123456789abcdef0123456789abcdef", Site: "datadoghq.com", Hostname: "db-1",
			Tags: []string{"env:prod", "managed_by:dba-agent"}}, nil
	}}
	state, err := d.Configure(context.Background(), api.Job{ID: "j-1"})
	if err != nil || state != "written" || asked != "j-1" {
		t.Fatalf("first: %q %v (asked %q)", state, err, asked)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`api_key: "0123456789abcdef0123456789abcdef"`, `site: "datadoghq.com"`, `hostname: "db-1"`,
		`  - "env:prod"`, `  - "managed_by:dba-agent"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("datadog.yaml lacks %q:\n%s", want, b)
		}
	}
	// a file that is there is kept, without asking the controller
	if err := os.WriteFile(path, []byte("api_key: mine\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	asked = ""
	state, err = d.Configure(context.Background(), api.Job{ID: "j-2"})
	if b, _ := os.ReadFile(path); err != nil || state != "kept" || asked != "" || string(b) != "api_key: mine\n" {
		t.Fatalf("kept: %q %v %q %s", state, err, asked, b)
	}

	// no key: nothing is written
	other := filepath.Join(t.TempDir(), "datadog.yaml")
	d = Datadog{Path: other, Fetch: func(context.Context, string) (api.DatadogConfig, error) {
		return api.DatadogConfig{}, errors.New("no Datadog API key")
	}}
	if _, err := d.Configure(context.Background(), api.Job{ID: "j-3"}); err == nil || !strings.Contains(err.Error(), "no Datadog API key") {
		t.Fatalf("no key: %v", err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("file written without a key: %v", err)
	}
}

func TestDatadogHealth(t *testing.T) {
	var ran string
	d := Datadog{Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = name + " " + strings.Join(args, " ")
		return []byte("Agent health: PASS\n"), nil
	}}
	if err := d.Health(context.Background()); err != nil || ran != "datadog-agent health" {
		t.Fatalf("pass: %v %q", err, ran)
	}
	d.Run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Agent health: FAIL\n=== 1 unhealthy components ===\nforwarder"), errors.New("exit status 1")
	}
	if err := d.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "unhealthy forwarder (the API key") {
		t.Fatalf("fail: %v", err)
	}
}
