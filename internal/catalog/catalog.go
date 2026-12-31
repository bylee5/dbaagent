// Package catalog names the rpmbuilder repositories and packages dba-agent works with
// (rpmbuilder catalog.yaml). It has no dependencies, so agent, controller and dbactl share it.
package catalog

import "strings"

// Repository IDs and package names of the DBA packages the agent manages itself.
const (
	AgentRepo    = "dba-agent1"
	AgentPackage = "dba-agent"
)

// Family is a repository ID without its trailing major version: mysql84 and mysql97 are both
// "mysql", node-exporter1 is "node-exporter". Repositories of one family ship the same package
// name, so a server keeps only one of them (DESIGN 6.1).
func Family(repoID string) string {
	f := strings.TrimRight(repoID, "0123456789")
	if f == "" {
		return repoID
	}
	return f
}

// packages maps a repository family to the package it ships when the names differ or the
// family ships one main package.
var packages = map[string]string{
	"mysql":             "mysql",
	"mysqlsh":           "mysql-shell",
	"xtrabackup":        "percona-xtrabackup", // xtrabackup84, xtrabackup97: one per MySQL major
	"mongodb":           "mongodb",
	"mongodb-tools":     "mongodb-tools",
	"mongosh":           "mongosh",
	"mysqltop":          "mysqltop",
	"mongodbtop":        "mongodbtop",
	"postgresql":        "postgresql",
	"postgres-exporter": "postgres-exporter",
	"postgresqltop":     "postgresqltop",
	"node-exporter":     "node-exporter",
	"mysqld-exporter":   "mysqld-exporter",
	"mongodb-exporter":  "mongodb-exporter",
	"dba-agent":         "dba-agent",
	"datadog-agent":     "datadog-agent",
	"aws-cli":           "aws-cli-v2", // not aws-cli: AL2023's awscli-2 obsoletes that name
	"cloudwatch-agent":  "amazon-cloudwatch-agent",
	"prometheus":        "prometheus",
	"grafana":           "grafana",
	"alertmanager":      "alertmanager",
	// Windows (docs/windows-mssql.md 4.1): the repositories are windows/<ID>/
	"windows-exporter": "windows-exporter",
	"sql-exporter":     "sql-exporter",
	"mssqltop":         "mssqltop",
}

// Package returns the main package of a repository, or "" if unknown.
func Package(repoID string) string { return packages[Family(repoID)] }

// Exporter describes a Prometheus exporter the agent installs and reports (DESIGN 9.2).
type Exporter struct {
	Name    string // scrape job name and http_sd type, e.g. node_exporter
	Repo    string // default repository ID
	Package string
	Unit    string // systemd unit
	Port    int
	// NeedsDB exporters connect to a database with an account the engine install creates.
	NeedsDB bool
	// Engine is the database the exporter watches; "" for the host's own (node_exporter).
	Engine string
	// Monitor marks a monitoring agent (datadog-agent, amazon-cloudwatch-agent) managed like an exporter: no port and
	// no Prometheus target; its own health command is checked instead, and it needs a
	// configuration file the package does not ship (docs/package-view.md 2.2, 2.3).
	Monitor bool
	// OS is "windows" for the Windows exporters (docs/windows-mssql.md 4.1); "" is Linux.
	OS string
}

// ForOS reports whether the exporter runs on goos (runtime.GOOS).
func (e Exporter) ForOS(goos string) bool { return osMatch(e.OS, goos) }

func osMatch(want, goos string) bool {
	if want == "" {
		return goos != "windows"
	}
	return want == goos
}

// RestartUnit is the systemd unit a conf restore may restart for a package's file
// (docs/conf-backup-redesign.md 13): the engines' servers and the exporters. "" for the rest
// (dba-agent, tools): their files are only written.
func RestartUnit(pkg string) string {
	switch pkg {
	case "mysql":
		return "mysqld.service"
	case "mongodb":
		return "mongod.service"
	case "postgresql":
		return "postgresql.service"
	}
	for _, e := range Exporters {
		if e.Package == pkg {
			return e.Unit
		}
	}
	return ""
}

// DatadogConfig is where datadog-agent reads its configuration.
const DatadogConfig = "/etc/datadog-agent/datadog.yaml"

// CloudWatchConfig is the operator's amazon-cloudwatch-agent configuration. dba-agent applies
// it when the server has none applied yet (docs/package-view.md 2.3).
const CloudWatchConfig = "/etc/cwagent/config.json"

// CloudWatchDir is where the amazon-cloudwatch-agent package is installed.
const CloudWatchDir = "/opt/aws/amazon-cloudwatch-agent"

// Exporters known to the agent.
var Exporters = []Exporter{
	{Name: "node_exporter", Repo: "node-exporter1", Package: "node-exporter", Unit: "node_exporter.service", Port: 9100},
	{Name: "mysqld_exporter", Repo: "mysqld-exporter0", Package: "mysqld-exporter", Unit: "mysqld_exporter.service", Port: 9104, NeedsDB: true, Engine: "mysql"},
	{Name: "mongodb_exporter", Repo: "mongodb-exporter0", Package: "mongodb-exporter", Unit: "mongodb_exporter.service", Port: 9216, NeedsDB: true, Engine: "mongodb"},
	{Name: "postgres_exporter", Repo: "postgres-exporter0", Package: "postgres-exporter", Unit: "postgres_exporter.service", Port: 9187, NeedsDB: true, Engine: "postgresql"},
	{Name: "datadog-agent", Repo: "datadog-agent7", Package: "datadog-agent", Unit: "datadog-agent.service", Monitor: true},
	{Name: "amazon-cloudwatch-agent", Repo: "cloudwatch-agent1", Package: "amazon-cloudwatch-agent", Unit: "amazon-cloudwatch-agent.service", Monitor: true},
	// Windows: the unit is the Windows service name
	{Name: "windows_exporter", Repo: "windows-exporter0", Package: "windows-exporter", Unit: "windows_exporter", Port: 9182, OS: "windows"},
	{Name: "sql_exporter", Repo: "sql-exporter0", Package: "sql-exporter", Unit: "sql_exporter", Port: 9399, NeedsDB: true, Engine: "mssql", OS: "windows"},
}

// ExporterByName returns the exporter called name.
func ExporterByName(name string) (Exporter, bool) {
	for _, e := range Exporters {
		if e.Name == name {
			return e, true
		}
	}
	return Exporter{}, false
}

// Tool is a command-line tool the agent installs with an engine and updates with tool_update.
type Tool struct {
	Package string // mysql-shell
	Repo    string // its repository: mysqlsh
	// Engine is the engine it comes with: mysql. "" is a tool of its own, for any host
	// (aws-cli-v2): installed and removed only when asked.
	Engine string
	// Backup tools must stay new enough for the installed server (D15); the controller's
	// pkg_compat rule for the server, when there is one, names their repository and minimum.
	Backup bool
	// OS is "windows" for the Windows tools; "" is Linux.
	OS string
	// Physical is the engine's physical backup tool (Percona XtraBackup, docs/backup-redesign.md
	// 4): needed only by servers whose settings take physical backups.
	Physical bool
	// EngineMajor tools come from the repository of the engine's major (xtrabackup84 for MySQL
	// 8.4, xtrabackup97 for 9.7): every major ships the same package name, and a build backs up
	// only its own major (rpmbuilder packages/percona).
	EngineMajor bool
	// TablePITR replays the shipped binlogs onto restored tables (pt-binlog-backfill,
	// docs/mysql-ops.md): needed only by partial restores with a point in time.
	TablePITR bool
}

// Tools are the tools tool_update knows (DESIGN 6.3, 7.2, 7.6).
var Tools = []Tool{
	{Package: "mysql-shell", Repo: "mysqlsh", Engine: "mysql", Backup: true},
	{Package: "mongodb-tools", Repo: "mongodb-tools100", Engine: "mongodb", Backup: true},
	{Package: "mongosh", Repo: "mongosh2", Engine: "mongodb"},
	// Percona XtraBackup (rpmbuilder percona-xtrabackup: xtrabackup84 for MySQL 8.4, xtrabackup97 for 9.7)
	{Package: "percona-xtrabackup", Repo: "xtrabackup84", Engine: "mysql", Physical: true, EngineMajor: true},
	// table point-in-time restores (rpmbuilder pt-binlog-backfill0)
	{Package: "pt-binlog-backfill", Repo: "pt-binlog-backfill0", Engine: "mysql", TablePITR: true},
	// the TUI monitors (rpmbuilder mysqltop0, mongodbtop0): no service, no data
	{Package: "mysqltop", Repo: "mysqltop0", Engine: "mysql"},
	{Package: "mongodbtop", Repo: "mongodbtop0", Engine: "mongodb"},
	{Package: "postgresqltop", Repo: "postgresqltop0", Engine: "postgresql"},
	{Package: "mssqltop", Repo: "mssqltop0", Engine: "mssql", OS: "windows"},
	// AWS CLI v2 (dba-repo aws-cli2): /usr/local/bin/aws, next to AL2023's own awscli-2
	{Package: "aws-cli-v2", Repo: "aws-cli2"},
}

// ForOS reports whether the tool runs on goos (runtime.GOOS).
func (t Tool) ForOS(goos string) bool { return osMatch(t.OS, goos) }

// RepoFor is the tool's repository on a server whose engine build is engineVersion: for an
// EngineMajor tool the engine's major (mysql 9.7.1 → xtrabackup97), else Repo.
func (t Tool) RepoFor(engineVersion string) string {
	if !t.EngineMajor {
		return t.Repo
	}
	er := RepoForVersion(t.Engine, engineVersion)
	if er == "" {
		return t.Repo
	}
	return Family(t.Repo) + er[len(Family(er)):]
}

// DisplayName is how a screen names a package: the repository for a package every major of
// which has the same name (percona-xtrabackup from xtrabackup84 → xtrabackup84), else the
// package. repo may be "" when not known: the default repository is shown.
func DisplayName(pkg, repo string) string {
	if t, ok := ToolByPackage(pkg); ok && t.EngineMajor {
		if repo == "" || Package(repo) != pkg {
			repo = t.Repo
		}
		return repo
	}
	return pkg
}

// ToolByPackage finds a tool by its package name.
func ToolByPackage(name string) (Tool, bool) {
	for _, t := range Tools {
		if t.Package == name {
			return t, true
		}
	}
	return Tool{}, false
}

// TrackedPackages are reported in the agent inventory when installed.
var TrackedPackages = []string{
	"dba-agent", "mysql", "mysql-shell", "percona-xtrabackup", "pt-binlog-backfill", "mongodb", "mongodb-tools", "mongosh", "mysqltop", "mongodbtop",
	"node-exporter", "mysqld-exporter", "mongodb-exporter", "datadog-agent",
	"aws-cli-v2", "amazon-cloudwatch-agent",
	"postgresql", "postgres-exporter", "postgresqltop", // docs/postgresql.md
	"prometheus", "alertmanager", "grafana", "dba-controller",
	"windows-exporter", "sql-exporter", "mssqltop", // Windows
}

// BackedUp are the server packages D15 applies to: a build is installed only if a backup
// tool for it is in the repository (DESIGN 6.3). A package listed here without a matching
// pkg_compat rule cannot be installed.
var BackedUp = map[string]bool{"mysql": true, "mongodb": true}

// PhysicalTool is the physical backup tool of an engine (percona-xtrabackup for mysql).
func PhysicalTool(engine string) (Tool, bool) {
	for _, t := range Tools {
		if t.Engine == engine && t.Physical {
			return t, true
		}
	}
	return Tool{}, false
}

// TablePITRTool replays binlogs onto restored tables (pt-binlog-backfill for mysql).
func TablePITRTool(engine string) (Tool, bool) {
	for _, t := range Tools {
		if t.Engine == engine && t.TablePITR {
			return t, true
		}
	}
	return Tool{}, false
}

// BackupTool is the backup tool of an engine (mysql-shell, mongodb-tools).
func BackupTool(engine string) (Tool, bool) {
	for _, t := range Tools {
		if t.Engine == engine && t.Backup {
			return t, true
		}
	}
	return Tool{}, false
}
