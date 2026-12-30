// Package config loads /etc/dba-controller/controller.yaml.
package config

import (
	"errors"
	"fmt"
	"github.com/bylee5/dbaagent/internal/controller/change"
	"net"
	"os"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/bylee5/dbaagent/internal/s3store"
)

// Duration is a time.Duration that also accepts a "d" (day) suffix in YAML, e.g. "90d".
type Duration time.Duration

// D returns d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// ParseDuration parses Go durations plus a whole-day form like "90d".
func ParseDuration(s string) (time.Duration, error) {
	var days int
	if _, err := fmt.Sscanf(s, "%dd", &days); err == nil && fmt.Sprintf("%dd", days) == s {
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

// Config is the controller configuration.
type Config struct {
	// AgentListen is the mTLS listener for agents (DESIGN 2.1: 8443).
	AgentListen string `yaml:"agent_listen"`
	// ServerNames are the DNS names / IPs put in the controller's server certificate.
	ServerNames []string `yaml:"server_names"`
	// ControllerURL is printed with new bootstrap tokens so operators can paste it into agent.yaml.
	ControllerURL string `yaml:"controller_url"`
	// OperatorSocket is the unix socket dbactl talks to (DESIGN 3.3).
	OperatorSocket string `yaml:"operator_socket"`
	// OperatorGroup owns the socket (mode 0660). Linux only.
	OperatorGroup string `yaml:"operator_group"`
	// StateDir holds the CA (ca.crt, ca.key).
	StateDir string `yaml:"state_dir"`
	// Admins are OS users granted admin in every env at startup.
	Admins []string `yaml:"admins"`
	// AgentCertValidity is the lifetime of agent client certificates.
	AgentCertValidity Duration `yaml:"agent_cert_validity"`
	// MasterKeyFile is the vault master key (DESIGN 3.5.5), created on first start.
	MasterKeyFile string `yaml:"master_key_file"`
	// SchedulerInterval is how often due schedules are looked for.
	SchedulerInterval Duration `yaml:"scheduler_interval"`
	// InsecureDevOperator, if set, is used as the caller's identity on platforms without
	// SO_PEERCRED (Windows/macOS development). It is ignored on Linux.
	InsecureDevOperator string `yaml:"insecure_dev_operator"`
	// Store selects the metadata store.
	Store StoreConfig `yaml:"store"`
	// Slack sends controller events (job failures, offline agents, secret reads) to Slack.
	Slack SlackConfig `yaml:"slack"`
	// OfflineAfter is how long without a heartbeat before an agent is reported offline.
	OfflineAfter Duration `yaml:"offline_after"`
	// MonitorInterval is how often offline agents, expired jobs and expiring certificates
	// are checked.
	MonitorInterval Duration `yaml:"monitor_interval"`
	// Prometheus serves http_sd targets and the controller's /metrics (DESIGN 9.2).
	Prometheus PrometheusConfig `yaml:"prometheus"`
	// Backup is the backup bucket; the controller deletes what retention no longer keeps
	// (D9). Empty bucket: no retention.
	Backup s3store.Config `yaml:"backup"`
	// RetentionInterval is how often retention runs (default 24h).
	RetentionInterval Duration `yaml:"retention_interval"`
	// Web is the web UI listener (docs/webui.md 3.4); empty Listen disables it.
	Web WebConfig `yaml:"web"`
	// Maintenance holds the default daily maintenance window of servers that have none set
	// (docs/server-edit.md 4.2).
	Maintenance MaintenanceConfig `yaml:"maintenance"`
	// Datadog is where datadog-agent sends data; its API key is in the vault
	// (dbactl datadog key set, docs/package-view.md 2.2).
	Datadog DatadogConfig `yaml:"datadog"`
	// Diag bounds the diagnostic bundles kept in the metadata database (docs/diag.md 6.2).
	Diag DiagConfig `yaml:"diag"`
	// Log is log analysis: the ClickHouse endpoint and where agents send (docs/log-collection.md 5.1).
	Log LogConfig `yaml:"log"`
	// Credential is periodic password rotation (docs/credential-rotate.md 5).
	Credential CredentialConfig `yaml:"credential"`
}

// CredentialConfig turns on periodic credential_rotate jobs.
type CredentialConfig struct {
	// RotateDays: rotate a managed engine's accounts in the next maintenance window once their
	// passwords are this many days old. 0 (the default) never does.
	RotateDays int `yaml:"rotate_days"`
}

// DiagConfig bounds diagnostic captures.
type DiagConfig struct {
	// MaxTotalGiB is the most bundle bytes kept; past it the oldest captures go (default 100, docs/diag.md Q11).
	MaxTotalGiB int `yaml:"max_total_gib"`
}

var datadogSite = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// DatadogConfig is the Datadog site every datadog-agent reports to.
type DatadogConfig struct {
	Site string `yaml:"site"` // default datadoghq.com
}

// MaintenanceConfig is the default maintenance window, "HH:MM-HH:MM" in Asia/Seoul.
type MaintenanceConfig struct {
	Default string `yaml:"default"`
}

// WebConfig is the web UI's HTTPS listener and sessions.
type WebConfig struct {
	// Listen, e.g. ":8444". Empty: no web UI (the default).
	Listen string `yaml:"listen"`
	// CertFile and KeyFile are a certificate from the company CA. Empty: the controller's
	// internal CA issues one for ServerNames.
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// ServerNames are the names operators type in the browser (default: server_names).
	ServerNames []string `yaml:"server_names"`
	// SessionIdle ends a session after this long without a request; 0 (the default) never
	// does (docs/webui.md 4.5).
	SessionIdle Duration `yaml:"session_idle"`
	// SessionMax ends a session this long after login (default 12h).
	SessionMax Duration `yaml:"session_max"`
	// TrustedProxies are load balancer addresses or CIDRs whose X-Forwarded-For is believed.
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// Names returns the web certificate names.
func (w WebConfig) Names(fallback []string) []string {
	if len(w.ServerNames) > 0 {
		return w.ServerNames
	}
	return fallback
}

func (w WebConfig) validate() error {
	if w.Listen == "" {
		return nil
	}
	if (w.CertFile == "") != (w.KeyFile == "") {
		return errors.New("web.cert_file and web.key_file go together")
	}
	if w.SessionIdle < 0 || w.SessionMax <= 0 || w.SessionMax < w.SessionIdle {
		return errors.New("web.session_idle must be 0 (no idle limit) or positive and not longer than web.session_max")
	}
	for _, p := range w.TrustedProxies {
		if net.ParseIP(p) == nil {
			if _, _, err := net.ParseCIDR(p); err != nil {
				return fmt.Errorf("web.trusted_proxies: %q is not an IP or CIDR", p)
			}
		}
	}
	return nil
}

// PrometheusConfig is the listener the monitoring EC2 scrapes; empty Listen disables it.
type PrometheusConfig struct {
	// Listen, e.g. ":9443". TLS with the controller's server certificate.
	Listen string `yaml:"listen"`
	// TokenFile holds the bearer token Prometheus sends (0600, dba-controller).
	TokenFile string `yaml:"token_file"`
}

// SlackConfig points at the webhook file, or names the channels a bot token posts to (the
// token is in the vault, slack.bot_token); both empty disables Slack.
type SlackConfig struct {
	// WebhooksFile is a 0600 YAML file mapping default/prod/stg/dev to incoming webhook URLs.
	WebhooksFile string `yaml:"webhooks_file"`
	// BotChannels maps default/prod/stg/dev to channel IDs for bot token delivery
	// (chat.postMessage). It returns the message's thread, where alert summaries go
	// (log-collection.md 10). Not with WebhooksFile.
	BotChannels map[string]string `yaml:"bot_channels"`
	// SocketMode puts a list under every alert that changes its grouping time or turns its kind
	// off (DESIGN 9.7). The controller dials out to Slack with the app-level token in the vault
	// (slack.app_token). It needs WebhooksFile or BotChannels, of the same Slack app.
	SocketMode bool `yaml:"socket_mode"`
}

// StoreConfig selects and locates the metadata store (DESIGN 2.1).
type StoreConfig struct {
	// Type is "mysql" (production) or "memory" (development only: everything is lost on restart).
	Type string `yaml:"type"`
	// MySQLCnf is a [client] option file with the metadata DB credentials (DESIGN 3.5.2).
	MySQLCnf string `yaml:"mysql_cnf"`
	// Database overrides the database named in MySQLCnf.
	Database string `yaml:"database"`
}

// Default returns the production defaults.
func Default() Config {
	return Config{
		AgentListen:       ":8443",
		OperatorSocket:    "/run/dba-controller/api.sock",
		OperatorGroup:     "dba-operators",
		StateDir:          "/var/lib/dba-controller",
		AgentCertValidity: Duration(90 * 24 * time.Hour),
		SchedulerInterval: Duration(10 * time.Second),
		MasterKeyFile:     "/etc/dba-controller/keys/master.key",
		OfflineAfter:      Duration(5 * time.Minute),
		MonitorInterval:   Duration(30 * time.Second),
		RetentionInterval: Duration(24 * time.Hour),
		Web:               WebConfig{SessionMax: Duration(12 * time.Hour)},
		Maintenance:       MaintenanceConfig{Default: change.DefaultWindow},
		Datadog:           DatadogConfig{Site: "datadoghq.com"},
		Diag:              DiagConfig{MaxTotalGiB: 100},
		Log:               defaultLog(),
		Store: StoreConfig{
			Type:     "mysql",
			MySQLCnf: "/etc/dba-controller/secrets/mysql.cnf",
			Database: "dba_controller",
		},
	}
}

// Load reads path over the defaults.
func Load(path string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, c.Validate()
}

// Validate checks required fields.
func (c Config) Validate() error {
	if c.Credential.RotateDays < 0 || c.Credential.RotateDays > 3650 {
		return fmt.Errorf("credential.rotate_days: 0 (off) to 3650, got %d", c.Credential.RotateDays)
	}
	if err := c.Backup.Validate(); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	if err := c.Web.validate(); err != nil {
		return err
	}
	if err := c.Log.validate(); err != nil {
		return err
	}
	if c.Slack.WebhooksFile != "" && len(c.Slack.BotChannels) > 0 {
		return errors.New("slack: webhooks_file or bot_channels, not both")
	}
	if c.Slack.SocketMode && c.Slack.WebhooksFile == "" && len(c.Slack.BotChannels) == 0 {
		return errors.New("slack.socket_mode needs webhooks_file or bot_channels")
	}
	if !datadogSite.MatchString(c.Datadog.Site) {
		return fmt.Errorf("datadog.site %q: a host name such as datadoghq.com or datadoghq.eu", c.Datadog.Site)
	}
	if _, err := change.ParseWindow(c.Maintenance.Default); err != nil {
		return fmt.Errorf("maintenance.default: %w", err)
	}
	switch {
	case c.AgentListen == "":
		return errors.New("agent_listen is required")
	case len(c.ServerNames) == 0:
		return errors.New("server_names is required (DNS name agents use to reach the controller)")
	case c.OperatorSocket == "":
		return errors.New("operator_socket is required")
	case c.StateDir == "":
		return errors.New("state_dir is required")
	case c.AgentCertValidity <= 0:
		return errors.New("agent_cert_validity must be positive")
	case c.MasterKeyFile == "":
		return errors.New("master_key_file is required")
	case c.OfflineAfter <= 0 || c.MonitorInterval <= 0:
		return errors.New("offline_after and monitor_interval must be positive")
	case c.Diag.MaxTotalGiB < 1 || c.Diag.MaxTotalGiB > 10000:
		return errors.New("diag.max_total_gib must be 1..10000")
	case c.SchedulerInterval <= 0:
		return errors.New("scheduler_interval must be positive")
	case c.Store.Type != "mysql" && c.Store.Type != "memory":
		return fmt.Errorf("store.type must be mysql or memory (got %q)", c.Store.Type)
	case c.Store.Type == "mysql" && c.Store.MySQLCnf == "":
		return errors.New("store.mysql_cnf is required for store.type mysql")
	case c.Prometheus.Listen != "" && c.Prometheus.TokenFile == "":
		return errors.New("prometheus.token_file is required with prometheus.listen")
	}
	return nil
}
