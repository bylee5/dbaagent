package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// Configurable is a Monitor that is of no use before the operator has configured it: an
// install without a configuration leaves the unit off, and only a start demands one.
type Configurable interface {
	Configured() bool
	// SourcePath is the file the operator writes.
	SourcePath() string
}

// configNone is the Configure state of a Configurable monitor without a configuration.
const configNone = "none"

// CloudWatch configures and checks amazon-cloudwatch-agent (docs/package-view.md 2.3). What to
// collect is the operator's choice, so dba-agent never makes a configuration up: it applies
// Source when nothing is applied yet, and otherwise leaves the applied one alone.
type CloudWatch struct {
	// Dir is the package's directory (/opt/aws/amazon-cloudwatch-agent).
	Dir string
	// Source is the operator's JSON (catalog.CloudWatchConfig).
	Source string
	// Run runs amazon-cloudwatch-agent-ctl.
	Run pkgmgr.Runner
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
}

// cwSteady is how long the agent must have been running: the unit is active the moment it
// starts, and a configuration the agent refuses ends it a little later.
const cwSteady = 5 * time.Second

func (c CloudWatch) ctl() string { return filepath.Join(c.Dir, "bin", "amazon-cloudwatch-agent-ctl") }

// Configured reports whether a configuration is applied: ctl keeps what it accepted in
// amazon-cloudwatch-agent.d, and a refused one as *.tmp. The translated .toml does not tell:
// it is there even when the last check refused it.
func (c CloudWatch) Configured() bool {
	etc := filepath.Join(c.Dir, "etc")
	if _, err := os.Stat(filepath.Join(etc, "amazon-cloudwatch-agent.json")); err == nil {
		return true
	}
	es, _ := os.ReadDir(filepath.Join(etc, "amazon-cloudwatch-agent.d"))
	for _, e := range es {
		if filepath.Ext(e.Name()) != ".tmp" {
			return true
		}
	}
	return false
}

func (c CloudWatch) SourcePath() string { return c.Source }

func (c CloudWatch) Configure(ctx context.Context, _ api.Job) (string, error) {
	if c.Configured() {
		return "kept", nil
	}
	if _, err := os.Stat(c.Source); errors.Is(err, os.ErrNotExist) {
		return configNone, nil
	} else if err != nil {
		return "", err
	}
	// auto: EC2, or a host outside AWS with credentials in common-config.toml; the error carries
	// what ctl said
	if _, err := c.Run(ctx, c.ctl(), "-a", "fetch-config", "-m", "auto", "-c", "file:"+c.Source); err != nil {
		return "", fmt.Errorf("%s was not applied: %w", c.Source, err)
	}
	return "applied", nil
}

// Health wants the agent running and past its start.
func (c CloudWatch) Health(ctx context.Context) error {
	out, err := c.Run(ctx, c.ctl(), "-a", "status")
	if err != nil {
		return err
	}
	var st struct {
		Status string `json:"status"`
		Start  string `json:"starttime"`
		Config string `json:"configstatus"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return fmt.Errorf("amazon-cloudwatch-agent-ctl -a status: %w", err)
	}
	if st.Status != "running" {
		return fmt.Errorf("amazon-cloudwatch-agent is %s, %s (see %s)", st.Status, st.Config,
			filepath.Join(c.Dir, "logs", "amazon-cloudwatch-agent.log"))
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	if at, err := time.Parse(time.RFC3339, st.Start); err == nil && now().Sub(at) < cwSteady {
		return errors.New("amazon-cloudwatch-agent has only just started")
	}
	return nil
}
