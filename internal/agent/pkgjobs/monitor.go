package pkgjobs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// Monitor is a monitoring agent managed like an exporter (catalog.Exporter.Monitor): it needs
// a configuration file the package does not ship, and it is checked with its own health
// command instead of /metrics (docs/package-view.md 2.2).
type Monitor interface {
	// Configure writes the configuration file for job j when there is none; it reports
	// "written" or "kept" (an existing file is never replaced); a Configurable one also
	// "applied" or "none".
	Configure(ctx context.Context, j api.Job) (string, error)
	// Health checks the running agent.
	Health(ctx context.Context) error
}

// Datadog configures and checks datadog-agent.
type Datadog struct {
	// Path is datadog.yaml (catalog.DatadogConfig).
	Path string
	// Owner owns the file (dd-agent, created by the package); "" leaves the owner alone.
	Owner string
	// Fetch asks the controller for the configuration of the running job.
	Fetch func(ctx context.Context, jobID string) (api.DatadogConfig, error)
	// Run runs datadog-agent health.
	Run pkgmgr.Runner
}

func (d Datadog) Configure(ctx context.Context, j api.Job) (string, error) {
	if _, err := os.Stat(d.Path); err == nil {
		return "kept", nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if d.Fetch == nil {
		return "", errors.New("no way to fetch the Datadog configuration")
	}
	c, err := d.Fetch(ctx, j.ID)
	if err != nil {
		return "", fmt.Errorf("fetching the Datadog configuration: %w", err)
	}
	if c.APIKey == "" {
		return "", errors.New("the controller has no Datadog API key (dbactl datadog key set)")
	}
	if err := os.MkdirAll(filepath.Dir(d.Path), 0o755); err != nil {
		return "", err
	}
	tmp := d.Path + ".tmp"
	if err := os.WriteFile(tmp, []byte(datadogYAML(c)), 0o640); err != nil {
		return "", err
	}
	if d.Owner != "" {
		if err := chownTo(tmp, d.Owner); err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
	}
	if err := os.Rename(tmp, d.Path); err != nil {
		return "", err
	}
	return "written", nil
}

// datadogYAML renders datadog.yaml; strings are double quoted, which YAML reads like JSON.
func datadogYAML(c api.DatadogConfig) string {
	var b strings.Builder
	b.WriteString("# written by dba-agent (docs/package-view.md 2.2); edits are kept\n")
	fmt.Fprintf(&b, "api_key: %s\n", strconv.Quote(c.APIKey))
	fmt.Fprintf(&b, "site: %s\n", strconv.Quote(c.Site))
	fmt.Fprintf(&b, "hostname: %s\n", strconv.Quote(c.Hostname))
	b.WriteString("tags:\n")
	for _, t := range c.Tags {
		fmt.Fprintf(&b, "  - %s\n", strconv.Quote(t))
	}
	return b.String()
}

func chownTo(path, owner string) error {
	u, err := user.Lookup(owner)
	if err != nil {
		return fmt.Errorf("user %s: %w", owner, err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return os.Chown(path, uid, gid)
}

func (d Datadog) Health(ctx context.Context) error {
	out, err := d.Run(ctx, "datadog-agent", "health")
	if err == nil {
		return nil
	}
	bad := unhealthy(string(out))
	if bad == "" {
		return fmt.Errorf("datadog-agent health: %w", err)
	}
	msg := "datadog-agent health: unhealthy " + bad
	if strings.Contains(bad, "forwarder") {
		msg += " (the API key is wrong or Datadog cannot be reached: see journalctl -u datadog-agent)"
	}
	return errors.New(msg)
}

// unhealthy reads the components listed under "=== N unhealthy components ===".
func unhealthy(out string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if strings.Contains(l, "unhealthy components ===") && i+1 < len(lines) {
			return strings.TrimSpace(lines[i+1])
		}
	}
	return ""
}
