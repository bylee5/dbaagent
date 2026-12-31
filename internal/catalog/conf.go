package catalog

// Configuration file formats (docs/conf-backup-redesign.md 3.3).
const (
	FormatINI  = "ini"  // [section] key = value (my.cnf, grafana.ini)
	FormatYAML = "yaml" // dotted paths (mongod.conf, datadog.yaml, prometheus.yml)
	FormatEnv  = "env"  // KEY=value (systemd EnvironmentFile)
	FormatText = "text" // anything else: no options, line diff only, nothing masked
)

// DefaultSecrets are the key fragments whose values are masked in a file of a package with no
// list of its own and in extra paths (docs/conf-backup-redesign.md 3.2).
var DefaultSecrets = []string{"password", "secret", "token", "api_key"}

// ConfFile is a configuration file (or a glob of them) of a package, conf-backed up while the
// package is installed (docs/conf-backup-redesign.md 3.1).
type ConfFile struct {
	Package string
	// Path is absolute; it may hold * and a ** directory wildcard (conf.d/**/*.yaml).
	Path   string
	Format string
	// Secrets are the key fragments whose values are masked (any case); nil means DefaultSecrets.
	Secrets []string
	// Engine marks the engine's own server file (my.cnf, mongod.conf): the agent watches it at
	// the engine's configured path, keeps it under the bucket path the config history always used
	// and exports its check times as dba_config_* metrics.
	Engine string
}

// SecretsOf are the key fragments masked in f.
func (f ConfFile) SecretsOf() []string {
	if f.Secrets == nil {
		return DefaultSecrets
	}
	return f.Secrets
}

// ConfFiles lists the configuration files of the packages dba-agent knows: rpmbuilder spec
// %config files (conf_dir /etc/<product>) and deploy/monitoring (checked 2026-12-15).
var ConfFiles = []ConfFile{
	// the engines: only "password" is masked, as before, so the copies keep their sha256
	{Package: "mysql", Path: "/etc/mysql/my.cnf", Format: FormatINI, Secrets: []string{"password"}, Engine: "mysql"},
	{Package: "mongodb", Path: "/etc/mongodb/mongod.conf", Format: FormatYAML, Secrets: []string{"password"}, Engine: "mongodb"},
	{Package: "postgresql", Path: "/etc/postgresql/postgresql.conf", Format: FormatText},
	{Package: "postgresql", Path: "/etc/postgresql/conf.d/*.conf", Format: FormatText},
	{Package: "postgresql", Path: "/etc/postgresql/pg_hba.conf", Format: FormatText},
	{Package: "postgresql", Path: "/etc/postgresql/pg_ident.conf", Format: FormatText},
	{Package: "postgres-exporter", Path: "/etc/postgres-exporter/postgres-exporter.env", Format: FormatEnv, Secrets: []string{"data_source_name"}},
	{Package: "mysqld-exporter", Path: "/etc/mysqld-exporter/my.cnf", Format: FormatINI, Secrets: []string{"password"}},
	{Package: "mysqld-exporter", Path: "/etc/mysqld-exporter/mysqld-exporter.env", Format: FormatEnv},
	{Package: "mongodb-exporter", Path: "/etc/mongodb-exporter/mongodb-exporter.env", Format: FormatEnv},
	{Package: "node-exporter", Path: "/etc/node-exporter/node-exporter.env", Format: FormatEnv},
	{Package: "datadog-agent", Path: DatadogConfig, Format: FormatYAML, Secrets: datadogSecrets},
	{Package: "datadog-agent", Path: "/etc/datadog-agent/conf.d/**/*.yaml", Format: FormatYAML, Secrets: datadogSecrets},
	{Package: "amazon-cloudwatch-agent", Path: CloudWatchConfig, Format: FormatText},
	{Package: "dba-agent", Path: "/etc/dba-agent/agent.yaml", Format: FormatYAML, Secrets: []string{"bootstrap_token", "password", "secret"}},
	{Package: "prometheus", Path: "/etc/prometheus/prometheus.yml", Format: FormatYAML, Secrets: promSecrets},
	{Package: "prometheus", Path: "/etc/prometheus/prometheus.env", Format: FormatEnv, Secrets: promSecrets},
	{Package: "prometheus", Path: "/etc/prometheus/rules/*.yml", Format: FormatYAML, Secrets: promSecrets},
	{Package: "alertmanager", Path: "/etc/alertmanager/alertmanager.yml", Format: FormatYAML, Secrets: amSecrets},
	{Package: "alertmanager", Path: "/etc/alertmanager/alertmanager.env", Format: FormatEnv, Secrets: amSecrets},
	{Package: "grafana", Path: "/etc/grafana/grafana.ini", Format: FormatINI, Secrets: grafanaSecrets},
	{Package: "grafana", Path: "/etc/grafana/provisioning/**/*.yml", Format: FormatYAML, Secrets: grafanaSecrets},
}

var (
	datadogSecrets = []string{"api_key", "app_key", "password", "pass", "token"}
	promSecrets    = []string{"password", "bearer_token", "credentials"}
	amSecrets      = []string{"api_url", "password", "token", "_key"}
	grafanaSecrets = []string{"password", "secret_key", "client_secret"}
)

// ExtraPackage stands for a server's extra paths in bucket keys and records.
const ExtraPackage = "_extra"

// Conf limits (docs/conf-backup-redesign.md 3.1).
const (
	ConfMaxFiles = 200     // files of one package (a glob)
	ConfMaxSize  = 1 << 20 // bytes of one file
)

// ConfFormat is the format of an extra path, from its name (docs/conf-backup-redesign.md 3.2).
func ConfFormat(path string) string {
	switch {
	case hasSuffix(path, ".cnf"), hasSuffix(path, ".ini"):
		return FormatINI
	case hasSuffix(path, ".yaml"), hasSuffix(path, ".yml"):
		return FormatYAML
	case hasSuffix(path, ".env"), len(path) > len("/etc/sysconfig/") && path[:len("/etc/sysconfig/")] == "/etc/sysconfig/":
		return FormatEnv
	}
	return FormatText
}

func hasSuffix(s, suf string) bool { return len(s) >= len(suf) && s[len(s)-len(suf):] == suf }

// ConfPackages are the packages that have configuration files, in catalog order.
func ConfPackages() []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range ConfFiles {
		if !seen[f.Package] {
			seen[f.Package] = true
			out = append(out, f.Package)
		}
	}
	return out
}
