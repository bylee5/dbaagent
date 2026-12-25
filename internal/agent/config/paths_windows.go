//go:build windows

package config

// DefaultPath is the agent.yaml the service reads (docs/windows-mssql.md 3.1).
const DefaultPath = `C:\ProgramData\dba-agent\agent.yaml`

// DefaultStateDir holds the key, certificates and the job state database.
const DefaultStateDir = `C:\ProgramData\dba-agent\state`

// SecretsDir holds the DB account files; only SYSTEM and Administrators may read them.
const SecretsDir = `C:\ProgramData\dba-agent\secrets`
