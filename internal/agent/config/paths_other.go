//go:build !windows

package config

// DefaultPath is the agent.yaml the service reads.
const DefaultPath = "/etc/dba-agent/agent.yaml"

// DefaultStateDir holds the key, certificates and the job state database.
const DefaultStateDir = "/var/lib/dba-agent"

// SecretsDir holds the DB account files (DESIGN 3.5.2).
const SecretsDir = "/etc/dba-agent/secrets"
