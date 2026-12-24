package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// LogConfig is log analysis (docs/log-collection.md 5.1). An empty ClickHouseURL turns it off.
type LogConfig struct {
	ClickHouseURL  string            `yaml:"clickhouse_url"`
	DatabasePrefix string            `yaml:"database_prefix"` // dba_logs → dba_logs_prod … (LA19)
	CAFile         string            `yaml:"ca_file"`         // private CA of ClickHouse
	Sink           string            `yaml:"sink"`            // DB server agents: relay (default) | direct
	SinkEnv        map[string]string `yaml:"sink_env"`        // per env, e.g. {dev: direct}
	CollectorSink  string            `yaml:"collector_sink"`  // collector agent: direct (default) | relay
	// S3KeepDays is how long uploaded log objects stay in the backup bucket once read (3.5.2).
	S3KeepDays int            `yaml:"s3_keep_days"`
	Relay      LogRelayConfig `yaml:"relay"`
	// ExportEvery is how often controller events go to ClickHouse (8).
	ExportEvery Duration          `yaml:"export_every"`
	AuthFail    LogAuthFailConfig `yaml:"auth_fail"`
	Summary     LogSummaryConfig  `yaml:"summary"`
}

// LogSummaryConfig is the alert summary (10): off unless Enabled is true, and then it runs when
// the model API key is in the vault (anthropic.api_key). Off by default since v0.5.68 (C3): the
// analysis belongs to the analysis system.
type LogSummaryConfig struct {
	Enabled     *bool    `yaml:"enabled"`      // default false (and needs the key)
	Model       string   `yaml:"model"`        // claude-opus-5-5
	Effort      string   `yaml:"effort"`       // low, medium (default), high, xhigh, max
	MinSeverity string   `yaml:"min_severity"` // warning (default) or critical: info alerts are not summarized
	Window      Duration `yaml:"window"`       // logs read before the alert (30m)
	Delay       Duration `yaml:"delay"`        // wait after the alert for its logs to arrive (2m)
	PerHost     Duration `yaml:"per_host"`     // at most one summary per server per 10m
	MaxInput    Size     `yaml:"max_input"`    // the model's input (64KiB)
	APIURL      string   `yaml:"api_url"`      // tests only: another Messages API base URL
}

// On says whether summaries are wanted.
func (c LogSummaryConfig) On() bool { return c.Enabled != nil && *c.Enabled }

// LogAuthFailConfig is the login-failure surge alert (11.4). Off by default since v0.5.68 (C3):
// the rows are collected either way.
type LogAuthFailConfig struct {
	Enabled     bool     `yaml:"enabled"`      // default false
	Every       Duration `yaml:"every"`        // 1m
	Window      Duration `yaml:"window"`       // 5m
	Warning     int      `yaml:"warning"`      // failures per server in window (20)
	Critical    int      `yaml:"critical"`     // 100
	SprayUsers  int      `yaml:"spray_users"`  // distinct users failing from one address (5)
	RepeatAfter Duration `yaml:"repeat_after"` // one alert per server per 30m
}

// LogRelayConfig bounds the relay so logs cannot crowd out the rest of the controller (5.5).
type LogRelayConfig struct {
	MaxInflight      int  `yaml:"max_inflight"`       // batches at once (32)
	MaxInflightBytes Size `yaml:"max_inflight_bytes"` // bodies being handled (256MiB)
}

// Size is a byte count written as 256MiB, 1GiB, 512KiB or a plain number.
type Size int64

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseSize(n.Value)
	if err != nil {
		return err
	}
	*s = Size(v)
	return nil
}

var reSize = regexp.MustCompile(`^(\d+)\s*(KiB|MiB|GiB)?$`)

// ParseSize reads a Size.
func ParseSize(s string) (int64, error) {
	m := reSize.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("size %q: a number with KiB, MiB or GiB", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	switch m[2] {
	case "KiB":
		n <<= 10
	case "MiB":
		n <<= 20
	case "GiB":
		n <<= 30
	}
	return n, nil
}

func defaultLog() LogConfig {
	return LogConfig{DatabasePrefix: "dba_logs", Sink: "relay", CollectorSink: "direct", S3KeepDays: 30,
		Relay:       LogRelayConfig{MaxInflight: 32, MaxInflightBytes: 256 << 20},
		ExportEvery: Duration(30 * time.Second),
		AuthFail: LogAuthFailConfig{Every: Duration(time.Minute), Window: Duration(5 * time.Minute), Warning: 20, Critical: 100,
			SprayUsers: 5, RepeatAfter: Duration(30 * time.Minute)},
		Summary: LogSummaryConfig{Model: "claude-opus-5-5", Effort: "medium", MinSeverity: "warning", Window: Duration(30 * time.Minute),
			Delay: Duration(2 * time.Minute), PerHost: Duration(10 * time.Minute), MaxInput: 64 << 10}}
}

var reDBPrefix = regexp.MustCompile(`^[a-z][a-z0-9_]{0,40}$`)

func (c LogConfig) validate() error {
	if c.S3KeepDays < 0 || c.S3KeepDays > 3650 {
		return errors.New("log.s3_keep_days: 0 (keep) to 3650")
	}
	if c.ClickHouseURL == "" {
		return nil
	}
	u, err := url.Parse(c.ClickHouseURL)
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("log.clickhouse_url %q: a URL without user or password", c.ClickHouseURL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")) {
		return fmt.Errorf("log.clickhouse_url %q: https only (http on loopback, for tests)", c.ClickHouseURL)
	}
	if !reDBPrefix.MatchString(c.DatabasePrefix) {
		return fmt.Errorf("log.database_prefix %q: lower-case letters, digits and _", c.DatabasePrefix)
	}
	okSink := func(s string) bool { return s == "relay" || s == "direct" }
	if !okSink(c.Sink) || !okSink(c.CollectorSink) {
		return errors.New("log.sink and log.collector_sink: relay or direct")
	}
	for env, s := range c.SinkEnv {
		if env != "prod" && env != "stg" && env != "dev" {
			return fmt.Errorf("log.sink_env: unknown env %q", env)
		}
		if !okSink(s) {
			return fmt.Errorf("log.sink_env.%s: relay or direct", env)
		}
	}
	if c.Relay.MaxInflight < 1 || c.Relay.MaxInflight > 1024 {
		return errors.New("log.relay.max_inflight: 1..1024")
	}
	if c.Relay.MaxInflightBytes < 16<<20 || c.Relay.MaxInflightBytes > 8<<30 {
		return errors.New("log.relay.max_inflight_bytes: 16MiB..8GiB")
	}
	if c.ExportEvery.D() < 5*time.Second || c.ExportEvery.D() > time.Hour {
		return errors.New("log.export_every: 5s..1h")
	}
	a := c.AuthFail
	switch {
	case a.Every.D() < 10*time.Second || a.Every.D() > time.Hour:
		return errors.New("log.auth_fail.every: 10s..1h")
	case a.Window.D() < a.Every.D() || a.Window.D() > 24*time.Hour:
		return errors.New("log.auth_fail.window: every..24h")
	case a.Warning < 1 || a.Critical < a.Warning:
		return errors.New("log.auth_fail: 1 <= warning <= critical")
	case a.SprayUsers < 2:
		return errors.New("log.auth_fail.spray_users: 2 or more")
	case a.RepeatAfter.D() < 0:
		return errors.New("log.auth_fail.repeat_after: not negative")
	}
	m := c.Summary
	switch {
	case !reModel.MatchString(m.Model):
		return fmt.Errorf("log.summary.model %q: a model ID such as claude-opus-5-5", m.Model)
	case m.Effort != "low" && m.Effort != "medium" && m.Effort != "high" && m.Effort != "xhigh" && m.Effort != "max":
		return errors.New("log.summary.effort: low, medium, high, xhigh or max")
	case m.MinSeverity != "warning" && m.MinSeverity != "critical":
		return errors.New("log.summary.min_severity: warning or critical")
	case m.Window.D() < time.Minute || m.Window.D() > 6*time.Hour:
		return errors.New("log.summary.window: 1m..6h")
	case m.Delay.D() < 0 || m.Delay.D() > 30*time.Minute:
		return errors.New("log.summary.delay: 0..30m")
	case m.PerHost.D() < 0:
		return errors.New("log.summary.per_host: not negative")
	case m.MaxInput < 4<<10 || m.MaxInput > 1<<20:
		return errors.New("log.summary.max_input: 4KiB..1MiB")
	}
	if m.APIURL != "" {
		u, err := url.Parse(m.APIURL)
		if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" &&
			!(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"))) {
			return fmt.Errorf("log.summary.api_url %q: https only (http on loopback, for tests)", m.APIURL)
		}
	}
	return nil
}

var reModel = regexp.MustCompile(`^claude-[a-z0-9.-]{1,60}$`)

// SinkOf is the sink of DB server agents in env.
func (c LogConfig) SinkOf(env string) string {
	if s, ok := c.SinkEnv[env]; ok {
		return s
	}
	return c.Sink
}
