package api

import "time"

// SystemStatus is the health of the system itself (GET /v1/system, docs/webui.md 6.15): the
// controller, its meta DB, ClickHouse and the outside services it uses. The DB servers are the
// server list's.
type SystemStatus struct {
	At         time.Time         `json:"at"`
	Controller SystemController  `json:"controller"`
	MetaDB     SystemMetaDB      `json:"meta_db"`
	ClickHouse *SystemClickHouse `json:"clickhouse,omitempty"` // nil when log collection is off
	Slack      SystemSlack       `json:"slack"`
	Prometheus SystemPrometheus  `json:"prometheus"`
	// Problems are the checks that failed, in Korean, the worst first.
	Problems []SystemProblem `json:"problems,omitempty"`
}

// SystemProblem is one failed check.
type SystemProblem struct {
	Part     string `json:"part"`     // controller, meta_db, clickhouse, slack, prometheus
	Severity string `json:"severity"` // critical, warning
	Text     string `json:"text"`
}

// SystemController is the controller process and its files.
type SystemController struct {
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
	// CAExpires is when the internal CA certificate ends: agents cannot renew after it.
	CAExpires time.Time `json:"ca_expires"`
	// AgentCertExpires and WebCertExpires are the listener certificates, made at start (the web
	// one may be a file, web.cert_file); zero when that listener is not up.
	AgentCertExpires time.Time `json:"agent_cert_expires,omitempty"`
	WebCertExpires   time.Time `json:"web_cert_expires,omitempty"`
	VaultSealedMode  bool      `json:"vault_sealed_mode"` // the master key is kept passphrase-encrypted
	VaultSealed      bool      `json:"vault_sealed"`      // not unsealed yet: secrets cannot be read
	StateDir         string    `json:"state_dir"`
	DiskFree         uint64    `json:"disk_free_bytes,omitempty"` // of the state directory; 0 unknown
	DiskTotal        uint64    `json:"disk_total_bytes,omitempty"`
}

// SystemMetaDB is the controller's MySQL.
type SystemMetaDB struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Schema string `json:"schema,omitempty"` // the last applied migration
}

// SystemClickHouse is the log store (log.clickhouse_url).
type SystemClickHouse struct {
	URL     string             `json:"url"`
	OK      bool               `json:"ok"`
	Error   string             `json:"error,omitempty"`
	Version string             `json:"version,omitempty"`
	Disks   []SystemDisk       `json:"disks,omitempty"`
	Envs    []SystemLogEnvSize `json:"envs,omitempty"` // the log databases, prod stg dev global
}

// SystemDisk is one ClickHouse disk.
type SystemDisk struct {
	Name  string `json:"name"`
	Free  uint64 `json:"free_bytes"`
	Total uint64 `json:"total_bytes"`
}

// SystemLogEnvSize is the size of one env's log database.
type SystemLogEnvSize struct {
	Env       string `json:"env"` // prod, stg, dev, global
	Rows      uint64 `json:"rows"`
	Bytes     uint64 `json:"bytes"`            // on disk
	TodayRows uint64 `json:"today_rows"`       // rows in today's partitions (KST)
	Oldest    string `json:"oldest,omitempty"` // the oldest partition day
	TTL       string `json:"ttl,omitempty"`    // of its main table
}

// SystemSlack is the alert delivery.
type SystemSlack struct {
	Configured bool       `json:"configured"`
	LastAt     *time.Time `json:"last_at,omitempty"` // the newest alert
	LastStatus string     `json:"last_status,omitempty"`
	Failed24h  int        `json:"failed_24h"` // failed or dropped in the last 24 hours
}

// SystemPrometheus is the monitoring server's service discovery (/sd).
type SystemPrometheus struct {
	Configured bool       `json:"configured"`
	LastSDAt   *time.Time `json:"last_sd_at,omitempty"` // since the controller started
}
