// Package catalog names the rpmbuilder repositories and packages dba-agent works with
// (rpmbuilder catalog.yaml). It has no dependencies, so agent, controller and dbactl share it.
package catalog

import "strings"

// Repository IDs and package names of the DBA packages the agent manages itself.
const (
	AgentRepo    = "dba-agent0"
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
	"mysql":            "mysql",
	"mysqlsh":          "mysql-shell",
	"pxb":              "percona-xtrabackup-84",
	"mongodb":          "mongodb",
	"mongodb-tools":    "mongodb-tools",
	"mongosh":          "mongosh",
	"mysqltop":         "mysqltop",
	"mongodbtop":       "mongodbtop",
	"node-exporter":    "node-exporter",
	"mysqld-exporter":  "mysqld-exporter",
	"mongodb-exporter": "mongodb-exporter",
	"dba-agent":        "dba-agent",
	"datadog-agent":    "datadog-agent",
	"prometheus":       "prometheus",
	"grafana":          "grafana",
	"alertmanager":     "alertmanager",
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
	// Monitor marks a monitoring agent (datadog-agent) managed like an exporter: no port and
	// no Prometheus target; its own health command is checked instead, and it needs a
	// configuration file the package does not ship (docs/package-view.md 2.2).
	Monitor bool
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

// Exporters known to the agent.
var Exporters = []Exporter{
	{Name: "node_exporter", Repo: "node-exporter1", Package: "node-exporter", Unit: "node_exporter.service", Port: 9100},
	{Name: "mysqld_exporter", Repo: "mysqld-exporter0", Package: "mysqld-exporter", Unit: "mysqld_exporter.service", Port: 9104, NeedsDB: true, Engine: "mysql"},
	{Name: "mongodb_exporter", Repo: "mongodb-exporter0", Package: "mongodb-exporter", Unit: "mongodb_exporter.service", Port: 9216, NeedsDB: true, Engine: "mongodb"},
	{Name: "datadog-agent", Repo: "datadog-agent7", Package: "datadog-agent", Unit: "datadog-agent.service", Monitor: true},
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
	Engine  string // the engine it comes with: mysql
	// Backup tools must stay new enough for the installed server (D15); the controller's
	// pkg_compat rule for the server, when there is one, names their repository and minimum.
	Backup bool
	// Physical is the engine's physical backup tool (Percona XtraBackup, docs/backup-redesign.md
	// 4): needed only by servers whose settings take physical backups.
	Physical bool
}

// Tools are the tools tool_update knows (DESIGN 6.3, 7.2, 7.6).
var Tools = []Tool{
	{Package: "mysql-shell", Repo: "mysqlsh", Engine: "mysql", Backup: true},
	{Package: "mongodb-tools", Repo: "mongodb-tools100", Engine: "mongodb", Backup: true},
	{Package: "mongosh", Repo: "mongosh2", Engine: "mongodb"},
	// Percona XtraBackup 8.4 (Percona's RPM in a repository named pxb84)
	{Package: "percona-xtrabackup-84", Repo: "pxb84", Engine: "mysql", Physical: true},
	// the TUI monitors (rpmbuilder mysqltop0, mongodbtop0): no service, no data
	{Package: "mysqltop", Repo: "mysqltop0", Engine: "mysql"},
	{Package: "mongodbtop", Repo: "mongodbtop0", Engine: "mongodb"},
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
	"dba-agent", "mysql", "mysql-shell", "percona-xtrabackup-84", "mongodb", "mongodb-tools", "mongosh", "mysqltop", "mongodbtop",
	"node-exporter", "mysqld-exporter", "mongodb-exporter", "datadog-agent",
	"prometheus", "alertmanager", "grafana", "dba-controller",
}

// BackedUp are the server packages D15 applies to: a build is installed only if a backup
// tool for it is in the repository (DESIGN 6.3). A package listed here without a matching
// pkg_compat rule cannot be installed.
var BackedUp = map[string]bool{"mysql": true, "mongodb": true}

// PhysicalTool is the physical backup tool of an engine (percona-xtrabackup-84 for mysql).
func PhysicalTool(engine string) (Tool, bool) {
	for _, t := range Tools {
		if t.Engine == engine && t.Physical {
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
