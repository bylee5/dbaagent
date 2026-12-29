package api

// Replica setup (docs/ha.md 6, stage 2): a MySQL replica made from the source's backup.

// ReplUser is the replication account the agent creates on a MySQL source.
const ReplUser = "dba_repl"

// ReplSecret is the vault name of the replication account's password, kept under the source.
const ReplSecret = "mysql." + ReplUser

// PGReplSecret is the vault name of the PostgreSQL replication role's password (docs/ha.md 6.4),
// kept under both servers.
const PGReplSecret = "postgresql." + ReplUser

// ReplSecretFor is the vault name of engine's replication password.
func ReplSecretFor(engine string) string {
	if engine == EnginePostgreSQL {
		return PGReplSecret
	}
	return ReplSecret
}

// ReplicaRequest asks for a replica (POST /v1/replicas, ?dry_run=1 only plans it).
type ReplicaRequest struct {
	Engine  string `json:"engine"`  // mysql | mongodb | postgresql
	Source  string `json:"source"`  // the source server
	Replica string `json:"replica"` // the server that becomes its replica (its data is replaced)
	// BackupID is the source's backup to start from; empty: the newest one that can be
	// restored on the replica.
	BackupID string `json:"backup_id,omitempty"`
	Confirm  string `json:"confirm,omitempty"` // the replica's hostname, when the plan asks for it
	// Restart lets a PostgreSQL source restart once when it listens on localhost only
	// (listen_addresses needs a restart).
	Restart bool `json:"restart,omitempty"`
}

// ReplicaPlan is what POST /v1/replicas would do.
type ReplicaPlan struct {
	OK      bool           `json:"ok"`
	Checks  []RestoreCheck `json:"checks"`
	Backup  *Backup        `json:"backup,omitempty"`
	Role    Role           `json:"role,omitempty"`
	Confirm bool           `json:"confirm"`
	Jobs    []Job          `json:"jobs,omitempty"` // as they will be created (secrets left out)
}

// ReplAccountParams are the params of repl_account on the source: the replication account's
// password, sealed to the source agent's job key.
type ReplAccountParams struct {
	Engine   string `json:"engine"`
	Replica  string `json:"replica"`  // for the job's record; PostgreSQL: the host pg_hba lets in
	Password string `json:"password"` // sealed
	// Restart (PostgreSQL) lets the source restart when listen_addresses must change.
	Restart bool `json:"restart,omitempty"`
}

// ReplAccountResult is repl_account's result (PostgreSQL; MySQL returns none).
type ReplAccountResult struct {
	Slot      string   `json:"slot,omitempty"`      // the physical replication slot for the replica
	Addresses []string `json:"addresses,omitempty"` // the replica's addresses in pg_hba.conf
	Restarted bool     `json:"restarted,omitempty"` // listen_addresses changed
}

// ReplicaStartParams are the params of replica_start on the replica, after the restore.
type ReplicaStartParams struct {
	Engine     string `json:"engine"`
	SourceHost string `json:"source_host"`
	SourcePort int    `json:"source_port"`
	// SourceUUID is the source's server_uuid: a physical restore copies it, and the replica
	// makes a new one before it connects.
	SourceUUID string `json:"source_uuid,omitempty"`
	Password   string `json:"password"` // sealed to the replica agent's job key
	// PostgreSQL (docs/ha.md 6.4): Secrets is an RSJoinSecrets as JSON sealed to the replica
	// agent's job key, with the source's dba_agent and dba_exporter passwords (a standby has
	// the source's roles). Rejoin: the old source of a switchover follows the new one
	// without a new copy of the data (no Secrets).
	Secrets string `json:"secrets,omitempty"`
	Rejoin  bool   `json:"rejoin,omitempty"`
}

// ReplicaStartResult is replica_start's result.
type ReplicaStartResult struct {
	ServerID   uint32 `json:"server_id"`
	ServerUUID string `json:"server_uuid"`
	NewUUID    bool   `json:"new_uuid,omitempty"`
	IO         string `json:"io"`
	SQL        string `json:"sql"`
	LagSeconds *int64 `json:"lag_seconds,omitempty"`
	// PostgreSQL
	Slot       string `json:"slot,omitempty"`        // the slot on the source
	OldDatadir string `json:"old_datadir,omitempty"` // the data directory moved aside
}

// MongoDB member add (docs/ha.md 6.2): rs_join on the new server, then rs_member_add on the
// primary.

// RSJoinParams are the params of rs_join: the new member takes the replica set's keyFile and
// the agent's account passwords, empties its data directory and waits to be added.
type RSJoinParams struct {
	Engine  string `json:"engine"`  // mongodb
	Primary string `json:"primary"` // host:port, for the job's record
	SetName string `json:"set_name"`
	// Secrets is an RSJoinSecrets as JSON, sealed to the member agent's job key.
	Secrets string `json:"secrets"`
}

// RSJoinSecrets are what the members of one replica set share.
type RSJoinSecrets struct {
	KeyFile   string            `json:"keyfile"`
	Passwords map[string]string `json:"passwords"` // account → password
}

// RSJoinResult is rs_join's result.
type RSJoinResult struct {
	Member    string `json:"member"`               // host:port
	OldDBPath string `json:"old_dbpath,omitempty"` // the data directory moved aside
}

// RSMemberAddParams are the params of rs_member_add on the primary.
type RSMemberAddParams struct {
	Engine string `json:"engine"`
	Member string `json:"member"` // host:port
	// WaitHours bounds the wait for the initial sync (default 24).
	WaitHours int `json:"wait_hours,omitempty"`
}

// RSMemberAddResult is rs_member_add's result.
type RSMemberAddResult struct {
	Member string `json:"member"`
	State  string `json:"state"`  // SECONDARY
	Voting bool   `json:"voting"` // the new member votes (and may become primary)
	Voters int    `json:"voters"` // voting members after the job
	Note   string `json:"note,omitempty"`
}

// Switchover (docs/ha.md 7.1): the replica becomes the source and the old source its replica.

// SwitchoverRequest asks for a switchover (POST /v1/switchovers, ?dry_run=1 only plans it).
type SwitchoverRequest struct {
	Engine  string `json:"engine"`  // mysql or mongodb
	Primary string `json:"primary"` // the source (PRIMARY) now
	Replica string `json:"replica"` // its replica (a SECONDARY), the new source
	Confirm string `json:"confirm,omitempty"`
}

// SwitchoverParams are the params of switchover_demote (Peer: the replica), switchover_promote
// (Peer: the old source) and switchover_revert (Peer: the replica). The agent reaches the peer
// as the replication account, whose password is sealed to its job key.
type SwitchoverParams struct {
	Engine   string `json:"engine"`
	Peer     string `json:"peer"` // host:port
	Password string `json:"password"`
	// WaitSeconds bounds the wait for the replica to catch up (demote, promote; default 60).
	WaitSeconds int `json:"wait_seconds,omitempty"`
}

// SwitchoverResult is the result of the switchover jobs.
type SwitchoverResult struct {
	GTID     string `json:"gtid,omitempty"`     // the old source's gtid_executed when it stopped writing
	Promoted bool   `json:"promoted,omitempty"` // promote: the replica left replication (no way back)
	Reverted bool   `json:"reverted,omitempty"` // demote or revert: the old source writes again
	LSN      string `json:"lsn,omitempty"`      // PostgreSQL demote: the old source's shutdown checkpoint
}

// FailoverBackfillRequest: POST /v1/failover-backfills (docs/ha.md 7.8). After a replica was
// promoted by hand because its source failed, the old source may hold transactions the replica
// never received. failover_backfill on the new source finds them (GTIDs only the old source
// has), checks them against the new source and, with Execute, replays their row changes there.
type FailoverBackfillRequest struct {
	Engine     string   `json:"engine"`      // mysql
	OldPrimary string   `json:"old_primary"` // the failed source, back up and read-only
	NewPrimary string   `json:"new_primary"` // the promoted replica, the source now
	Include    []string `json:"include,omitempty"`
	Exclude    []string `json:"exclude,omitempty"`
	Execute    bool     `json:"execute,omitempty"` // false: find and check only
	Confirm    string   `json:"confirm,omitempty"`
}

// FailoverBackfillParams are the params of failover_backfill on the new source: Peer is the old
// source, reached as the replication account (password sealed to the job key).
type FailoverBackfillParams struct {
	Engine   string   `json:"engine"`
	Peer     string   `json:"peer"` // host:port
	Password string   `json:"password"`
	Include  []string `json:"include,omitempty"`
	Exclude  []string `json:"exclude,omitempty"`
	Execute  bool     `json:"execute,omitempty"`
}

// FailoverBackfillResult is the result of failover_backfill.
type FailoverBackfillResult struct {
	Missing    string `json:"missing"`              // GTIDs only the old source has ("" nothing to do)
	Files      int    `json:"files,omitempty"`      // binlog files read from the old source
	Conflicts  bool   `json:"conflicts,omitempty"`  // rows on the new source differ from what the changes expect
	Report     string `json:"report,omitempty"`     // the conflicts report (its last lines)
	Statements int    `json:"statements,omitempty"` // row changes found (applied when Applied)
	Applied    bool   `json:"applied,omitempty"`
	Verify     string `json:"verify,omitempty"`
}

// RSStepDownParams are the params of rs_stepdown (MongoDB switchover, docs/ha.md 7.2) on the
// PRIMARY: Target, a voting SECONDARY, becomes the PRIMARY.
type RSStepDownParams struct {
	Engine string `json:"engine"`
	Target string `json:"target"` // host:port as in the replica set config
	// WaitSeconds bounds the wait for Target to become the PRIMARY (default 120).
	WaitSeconds int `json:"wait_seconds,omitempty"`
}

// RSStepDownResult is the result of rs_stepdown.
type RSStepDownResult struct {
	Target   string `json:"target"`
	Primary  string `json:"primary,omitempty"`  // the PRIMARY at the end
	Priority int64  `json:"priority,omitempty"` // Target's priority after the job
}

// ReplicaRemoveRequest asks to remove a member from a MongoDB replica set (POST
// /v1/replicas/remove, ?dry_run=1 only plans it).
type ReplicaRemoveRequest struct {
	Engine  string `json:"engine"`  // mongodb
	Primary string `json:"primary"` // the PRIMARY's hostname
	Member  string `json:"member"`  // host:port of the member to remove
	Confirm string `json:"confirm,omitempty"`
}

// RSMemberRemoveParams are the params of rs_member_remove on the PRIMARY.
type RSMemberRemoveParams struct {
	Engine string `json:"engine"`
	Member string `json:"member"`
}

// RSMemberRemoveResult is the result of rs_member_remove.
type RSMemberRemoveResult struct {
	Member  string   `json:"member"`
	Removed bool     `json:"removed"`         // false: it was not in the set (a resumed job)
	Voters  int      `json:"voters"`          // voting members after the job
	Voted   []string `json:"voted,omitempty"` // joining members given a vote to keep the voters odd
	Note    string   `json:"note,omitempty"`
}

// RollingUpgradeRequest asks for a MySQL major upgrade of a source and its replica with a
// switchover between (POST /v1/rolling-upgrades, ?dry_run=1 only plans it; docs/ha.md 7.5).
type RollingUpgradeRequest struct {
	Engine  string `json:"engine"`            // mysql (default) | mongodb
	Primary string `json:"primary"`           // the source (PRIMARY) now; upgraded last
	Replica string `json:"replica"`           // its replica, upgraded first; MongoDB: the SECONDARY that becomes PRIMARY (the other secondaries are upgraded too)
	Repo    string `json:"repo"`              // the target repository: mysql2610, mongodb90
	Version string `json:"version,omitempty"` // default: the latest in Repo
	Confirm string `json:"confirm,omitempty"`
}
