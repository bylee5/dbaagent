// Package config loads /etc/dba-agent/agent.yaml (C:\ProgramData\dba-agent\agent.yaml on Windows).
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Config is the agent configuration.
type Config struct {
	// ControllerURL, e.g. https://dba-controller.internal:8443
	ControllerURL string `yaml:"controller_url"`
	// Env must match the env the bootstrap token was issued for (DESIGN 3.6).
	Env api.Env `yaml:"env"`
	// Hostname defaults to the OS hostname.
	Hostname string `yaml:"hostname"`
	// BootstrapToken is used once, when StateDir holds no certificate yet.
	BootstrapToken string `yaml:"bootstrap_token"`
	// CAFingerprint is the hex sha256 of the controller CA, printed by `dbactl agent token`.
	CAFingerprint string `yaml:"ca_fingerprint"`
	// StateDir holds the key, certificates and the job state database.
	StateDir          string        `yaml:"state_dir"`
	HeartbeatInterval time.Duration `yaml:"heartbeat_interval"`
	// PollWait is the long-poll duration for jobs/next.
	PollWait time.Duration `yaml:"poll_wait"`
	// CertRenewCheck is how often the client certificate's remaining lifetime is checked;
	// it is renewed once less than a third of its lifetime is left (DESIGN 3.1).
	CertRenewCheck time.Duration `yaml:"cert_renew_check"`
	// RepoBaseURL is the rpmbuilder repository root (auto.conf BASE_URL), e.g.
	// https://dba-repo.s3.ap-northeast-2.amazonaws.com. Package jobs fail without it.
	RepoBaseURL string `yaml:"repo_base_url"`
	// MetricsListen is where /metrics is served for Prometheus (DESIGN 9.2); "" disables it.
	MetricsListen string `yaml:"metrics_listen"`
	// InventoryInterval is how often the inventory is collected and sent when it changed.
	InventoryInterval time.Duration `yaml:"inventory_interval"`
	// Backup is the S3 bucket backups and binary logs go to (DESIGN 8); empty disables them.
	Backup s3store.Config `yaml:"backup"`
	// OplogEvery is how often new MongoDB oplog entries are shipped (DESIGN 7.8): the RPO.
	OplogEvery time.Duration `yaml:"oplog_every"`
	// ConfigEvery, when set, overrides the interval of the server's conf policy
	// (docs/conf-backup-redesign.md 5.1); for labs and tests. 0 (the default) follows the policy.
	ConfigEvery time.Duration `yaml:"config_every"`
	// MSSQL locates the SQL Server instance on Windows hosts (docs/windows-mssql.md 5.1).
	MSSQL MSSQLConfig `yaml:"mssql"`
}

// MSSQLConfig is the agent.yaml mssql section (docs/windows-mssql.md 5.1).
type MSSQLConfig struct {
	// Instance picks the instance when a host has more than one: MSSQLSERVER for the default
	// instance or the instance name (SQLEXPRESS). Empty: the only instance found.
	Instance string `yaml:"instance"`
	// Server overrides the address the agent connects to (host,port); tests and hosts where
	// the instance does not listen on localhost.
	Server string `yaml:"server"`
	// BackupDir is where BACKUP DATABASE/LOG write before the upload (docs/windows-mssql.md 5.2).
	// Empty: <the instance's BackupDirectory>\dba-agent.
	BackupDir string `yaml:"backup_dir"`
	// BackupDirLocal is the same directory as the agent sees it, when SQL Server runs elsewhere
	// (a test container with a bind mount). Empty: BackupDir.
	BackupDirLocal string `yaml:"backup_dir_local"`
	// LogEvery is how often log backups are taken (the RPO); 0 is 5 minutes.
	LogEvery time.Duration `yaml:"log_every"`
}

// LogEveryOr is LogEvery, or def when unset.
func (m MSSQLConfig) LogEveryOr(def time.Duration) time.Duration {
	if m.LogEvery > 0 {
		return m.LogEvery
	}
	return def
}

// Default returns production defaults.
func Default() Config {
	return Config{
		StateDir:          DefaultStateDir,
		HeartbeatInterval: 30 * time.Second,
		PollWait:          30 * time.Second,
		CertRenewCheck:    time.Hour,
		MetricsListen:     ":9900",
		InventoryInterval: 5 * time.Minute,
		OplogEvery:        5 * time.Minute,
	}
}

// Load reads path over the defaults and fills Hostname from the OS if empty.
func Load(path string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.Hostname == "" {
		if c.Hostname, err = os.Hostname(); err != nil {
			return c, err
		}
	}
	return c, c.Validate()
}

var hexFP = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate checks required fields.
func (c *Config) Validate() error {
	u, err := url.Parse(c.ControllerURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("controller_url must be an https URL")
	}
	if !c.Env.Valid() {
		return fmt.Errorf("env must be prod, stg or dev (got %q)", c.Env)
	}
	c.CAFingerprint = strings.ToLower(strings.ReplaceAll(c.CAFingerprint, ":", ""))
	if !hexFP.MatchString(c.CAFingerprint) {
		return errors.New("ca_fingerprint must be the 64-hex sha256 printed by `dbactl agent token`")
	}
	if c.StateDir == "" || c.Hostname == "" {
		return errors.New("state_dir and hostname are required")
	}
	if c.RepoBaseURL != "" {
		if err := checkRepoURL(c.RepoBaseURL); err != nil {
			return err
		}
	}
	if err := c.Backup.Validate(); err != nil {
		return err
	}
	if c.HeartbeatInterval <= 0 || c.PollWait <= 0 || c.CertRenewCheck <= 0 || c.InventoryInterval <= 0 || c.OplogEvery <= 0 || c.ConfigEvery < 0 {
		return errors.New("heartbeat_interval, poll_wait, cert_renew_check, inventory_interval and oplog_every must be positive, config_every not negative")
	}
	return nil
}

// checkRepoURL accepts https, and http only on a loopback address (local test repositories).
func checkRepoURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return fmt.Errorf("repo_base_url %q is not a URL", s)
	}
	switch {
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()):
		return nil
	}
	return fmt.Errorf("repo_base_url must be https (got %q)", s)
}
