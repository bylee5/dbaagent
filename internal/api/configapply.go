package api

// ConfigApplyParams are the params of config_apply (docs/config-apply.md): options to set in
// the engine's configuration file and apply to the running server.
type ConfigApplyParams struct {
	Engine string            `json:"engine"`
	Set    map[string]string `json:"set"`
	// Restart allows a restart when an option cannot change on a running server.
	Restart bool `json:"restart,omitempty"`
}

// ConfigApplyOption is one option in the config_apply result.
type ConfigApplyOption struct {
	Name    string `json:"name"`              // as written in the file (e.g. loose_server_audit_logging)
	Old     string `json:"old,omitempty"`     // in the file before
	New     string `json:"new"`               // in the file now
	Running string `json:"running,omitempty"` // what the server runs at the end
	Applied string `json:"applied,omitempty"` // live (SET GLOBAL) | restart
}

// ConfigApplyResult is the config_apply result.
type ConfigApplyResult struct {
	Engine    string              `json:"engine"`
	File      string              `json:"file"`
	Options   []ConfigApplyOption `json:"options"`
	Restarted bool                `json:"restarted,omitempty"`
}

// ConfigPresets are named option sets for dbactl config apply --preset.
var ConfigPresets = map[string]ConfigApplyParams{
	// log-collection.md 11.2: connections and DDL/DCL statements, without reads
	"mysql-audit": {Engine: EngineMySQL, Set: map[string]string{
		"server_audit_logging": "ON", "server_audit_events": "CONNECT,QUERY_DDL,QUERY_DCL"}},
	"mysql-audit-off": {Engine: EngineMySQL, Set: map[string]string{"server_audit_logging": "OFF"}},
}
