package api

import "time"

// CredentialAccounts are the database accounts credential_rotate gives new passwords, per
// engine, in the order it changes them: the agent's own account last
// (docs/credential-rotate.md 1).
var CredentialAccounts = map[string][]string{
	EngineMySQL:      {"exporter", "root", "dba_agent"},
	EngineMongoDB:    {"dba_exporter", "dba_backup", "dba_admin"},
	EngineMSSQL:      {"dba_exporter", "dba_agent"},
	EnginePostgreSQL: {"dba_exporter", "dba_agent"},
}

// CredentialSecret is the escrow name of an engine's account (DESIGN 3.5.6).
func CredentialSecret(engine, account string) string { return engine + "." + account }

// CredentialRotateParams are the params of credential_rotate.
type CredentialRotateParams struct {
	Engine   string   `json:"engine"`
	Accounts []string `json:"accounts,omitempty"` // empty: every account of the engine
}

// CredentialStatus is one account's password as the escrow knows it (GET /v1/credentials):
// never the value.
type CredentialStatus struct {
	Hostname  string     `json:"hostname"`
	Env       Env        `json:"env"`
	Engine    string     `json:"engine"`
	Account   string     `json:"account"`
	Secret    string     `json:"secret"`
	Version   int        `json:"version"`
	ChangedAt time.Time  `json:"changed_at"`
	ChangedBy string     `json:"changed_by,omitempty"`
	DueAt     *time.Time `json:"due_at,omitempty"` // when periodic rotation (credential.rotate_days) is due
}
