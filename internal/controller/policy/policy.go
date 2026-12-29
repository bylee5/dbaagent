// Package policy decides who may create which job in which environment (DESIGN 3.6).
// It is pure: no I/O, so every rule is covered by table tests.
package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/bylee5/dbaagent/internal/api"
)

// Job types known to the controller. Agents reject types they do not implement.
const (
	JobNoop            = "noop"
	JobInstall         = "install"
	JobUpdate          = "update"
	JobBackup          = "backup"
	JobRestore         = "restore"
	JobRestoreTest     = "restore_test"
	JobExporterInstall = "exporter_install"
	JobExporterUpdate  = "exporter_update"
	JobAgentUpdate     = "agent_update"
	JobToolUpdate      = "tool_update"
	JobMajorUpgrade    = "major_upgrade"
	JobUpgradeCheck    = "upgrade_check" // read-only checks before a major upgrade
	JobMongoFCV        = "mongodb_fcv"   // raise featureCompatibilityVersion after one
	JobPkgVersions     = "pkg_versions"
	// server changes (docs/server-edit.md)
	JobToolInstall    = "tool_install"
	JobToolRemove     = "tool_remove"
	JobExporterRemove = "exporter_remove"
	JobService        = "service"
	JobEngineRemove   = "engine_remove"
	// backup storage (docs/backup-redesign.md 8)
	JobBackupDelete   = "backup_delete"   // local copies; created by DELETE /v1/backups/{id}
	JobBackupCopy     = "backup_copy"     // a local backup to S3
	JobStorageCheck   = "storage_check"   // can the host write and read a storage
	JobRestoreCleanup = "restore_cleanup" // delete the data directories a restore moved aside
	// conf backup (docs/conf-backup-redesign.md 4.2)
	JobConfBackup  = "conf_backup"  // a manual conf backup; created by POST /v1/conf/backups
	JobConfDelete  = "conf_delete"  // local file copies; created by retention and DELETE /v1/conf/backups/{id}
	JobConfRestore = "conf_restore" // write a file back from a copy; created by POST /v1/conf/restores
	// diagnostic capture (docs/diag.md 5.6)
	JobDiagCapture = "diag_capture" // collect DB and OS state now; changes nothing
	// SQL Server (docs/windows-mssql.md 5.1)
	JobMSSQLAdopt = "mssql_adopt" // create the dba_agent login with an administrator login given once
	JobMSSQLPatch = "mssql_patch" // a CU or GDR; created by POST /v1/mssql/patches (docs/mssql-patch.md)
	// a new SQL Server; created by POST /v1/mssql/installs (docs/mssql-install.md)
	JobMSSQLInstall = "mssql_install"
	// password rotation (docs/credential-rotate.md)
	JobCredentialRotate = "credential_rotate"
	// lost secrets (docs/credential-reset.md)
	JobSecretRestore   = "secret_restore"   // write the local secret files back from the escrow
	JobCredentialReset = "credential_reset" // new passwords without the old ones (restarts MySQL, MongoDB)
	// settings (docs/config-apply.md)
	JobConfigApply = "config_apply"
	// replica setup (docs/ha.md 6); created by POST /v1/replicas
	JobReplAccount  = "repl_account"  // the replication account on the source
	JobReplicaStart = "replica_start" // point the restored replica at its source
	JobRSJoin       = "rs_join"       // MongoDB: the new member takes the set's keyFile and passwords
	JobRSMemberAdd  = "rs_member_add" // MongoDB: the primary adds the new member
	// switchover (docs/ha.md 7.1); created by POST /v1/switchovers
	JobSwitchoverDemote  = "switchover_demote"  // the source stops writing, waits for the replica
	JobSwitchoverPromote = "switchover_promote" // the replica becomes the source
	JobSwitchoverRevert  = "switchover_revert"  // the old source writes again after a failed promote
	JobRSStepDown        = "rs_stepdown"        // MongoDB: the PRIMARY hands over to a SECONDARY (7.2)
	JobRSMemberRemove    = "rs_member_remove"   // MongoDB: the PRIMARY removes a member (7.3)
	// after a promotion by hand (docs/ha.md 7.8); created by POST /v1/failover-backfills
	JobFailoverBackfill = "failover_backfill" // the new source replays what only the old source has
)

var knownTypes = map[string]bool{
	JobNoop: true, JobInstall: true, JobUpdate: true, JobBackup: true, JobRestore: true,
	JobRestoreTest: true, JobExporterInstall: true, JobExporterUpdate: true,
	JobAgentUpdate: true, JobToolUpdate: true, JobMajorUpgrade: true, JobPkgVersions: true,
	JobUpgradeCheck: true, JobMongoFCV: true,
	JobToolInstall: true, JobToolRemove: true, JobExporterRemove: true, JobService: true, JobEngineRemove: true,
	JobBackupDelete: true, JobBackupCopy: true, JobStorageCheck: true, JobRestoreCleanup: true,
	JobConfBackup: true, JobConfDelete: true, JobConfRestore: true,
	JobDiagCapture: true, JobMSSQLAdopt: true, JobMSSQLPatch: true, JobMSSQLInstall: true, JobCredentialRotate: true,
	JobSecretRestore: true, JobCredentialReset: true, JobConfigApply: true,
	JobReplAccount: true, JobReplicaStart: true, JobRSJoin: true, JobRSMemberAdd: true,
	JobSwitchoverDemote: true, JobSwitchoverPromote: true, JobSwitchoverRevert: true,
	JobRSStepDown: true, JobRSMemberRemove: true, JobFailoverBackfill: true,
}

// ErrForbidden is returned for requests no role may make (e.g. restoring dev data into prod).
var ErrForbidden = errors.New("forbidden by environment policy")

// Requirement is what a job creation needs.
type Requirement struct {
	MinRole     api.Role
	NeedConfirm bool // CreateJobRequest.Confirm must equal the target hostname
	Reason      string
}

// restoreParams are the fields of restore params that matter for policy.
type restoreParams struct {
	Mode      string  `json:"mode"`       // new-host | in-place | partial
	SourceEnv api.Env `json:"source_env"` // env of the backup being restored; empty = same env
}

// ForJob returns the requirement for creating a job of jobType on a host in env.
func ForJob(jobType string, env api.Env, params json.RawMessage) (Requirement, error) {
	if !knownTypes[jobType] {
		return Requirement{}, fmt.Errorf("unknown job type %q", jobType)
	}
	if !env.Valid() {
		return Requirement{}, fmt.Errorf("invalid env %q", env)
	}
	prod := env == api.EnvProd

	switch jobType {
	case JobInstall, JobUpdate, JobExporterInstall, JobExporterUpdate, JobAgentUpdate, JobToolUpdate,
		JobToolInstall, JobToolRemove, JobExporterRemove:
		return Requirement{MinRole: api.RoleOperator, NeedConfirm: prod, Reason: "changes packages"}, nil

	case JobService:
		return Requirement{MinRole: api.RoleOperator, NeedConfirm: prod, Reason: "stops or starts a service"}, nil

	case JobEngineRemove:
		// the data stays, but the server is gone until someone installs it again
		return Requirement{MinRole: api.RoleAdmin, NeedConfirm: true, Reason: "removes the database server"}, nil

	case JobUpgradeCheck:
		return Requirement{MinRole: api.RoleOperator, Reason: "checks a major upgrade (changes nothing)"}, nil

	case JobMajorUpgrade, JobMongoFCV:
		r := Requirement{MinRole: api.RoleOperator, NeedConfirm: true, Reason: "major upgrade"}
		if prod {
			r.MinRole = api.RoleAdmin
		}
		return r, nil

	case JobRestore, JobRestoreTest:
		var p restoreParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &p); err != nil {
				return Requirement{}, fmt.Errorf("restore params: %w", err)
			}
		}
		src := p.SourceEnv
		if src == "" {
			src = env
		}
		if !src.Valid() {
			return Requirement{}, fmt.Errorf("invalid source_env %q", src)
		}
		// non-prod data must never be loaded into prod
		if prod && src != api.EnvProd {
			return Requirement{}, fmt.Errorf("%w: restoring %s backup into prod", ErrForbidden, src)
		}
		r := Requirement{MinRole: api.RoleOperator, Reason: "restore"}
		if src == api.EnvProd && !prod {
			r.MinRole, r.Reason = api.RoleAdmin, "prod data into "+string(env)
		}
		if jobType == JobRestore && p.Mode == "in-place" {
			r.NeedConfirm = true
			if prod {
				r.MinRole = api.RoleAdmin
			}
		}
		return r, nil

	case JobPkgVersions:
		return Requirement{MinRole: api.RoleViewer, Reason: "read-only package query"}, nil

	case JobBackupDelete:
		// the controller creates it for DELETE /v1/backups/{id}, which checks the backup's kind
		return Requirement{MinRole: api.RoleAdmin, Reason: "deletes backups"}, nil

	case JobConfDelete:
		// the controller creates it (retention, deleting a manual file backup)
		return Requirement{MinRole: api.RoleAdmin, Reason: "deletes file copies"}, nil

	case JobConfRestore:
		// docs/conf-backup-redesign.md 13: operator, admin and the host name in prod
		r := Requirement{MinRole: api.RoleOperator, Reason: "writes a configuration file back"}
		if prod {
			r.MinRole, r.NeedConfirm = api.RoleAdmin, true
		}
		return r, nil

	case JobReplAccount, JobReplicaStart, JobRSJoin, JobRSMemberAdd,
		JobSwitchoverDemote, JobSwitchoverPromote, JobSwitchoverRevert, JobRSStepDown, JobRSMemberRemove:
		// the replica's data is replaced first (restore), so its rules are the restore's
		r := Requirement{MinRole: api.RoleOperator, Reason: "sets up replication"}
		if prod {
			r.MinRole, r.NeedConfirm = api.RoleAdmin, true
		}
		return r, nil

	case JobFailoverBackfill:
		// docs/ha.md 7.8: finding and checking reads only; replaying writes to the source, admin
		// and the host name in prod
		var p api.FailoverBackfillParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &p); err != nil {
				return Requirement{}, fmt.Errorf("params: %w", err)
			}
		}
		r := Requirement{MinRole: api.RoleOperator, Reason: "finds the old source's lost transactions"}
		if p.Execute {
			r.Reason = "replays the old source's lost transactions on the new source"
			if prod {
				r.MinRole, r.NeedConfirm = api.RoleAdmin, true
			}
		}
		return r, nil

	case JobMSSQLAdopt:
		// a sysadmin login on the instance: the env's admin, and the host name in prod
		return Requirement{MinRole: api.RoleAdmin, NeedConfirm: prod, Reason: "creates the dba_agent sysadmin login"}, nil

	case JobMSSQLPatch:
		// docs/mssql-patch.md 5.2: prod admin; a restart by the agent or a branch change admin
		// everywhere
		var p api.MSSQLPatchParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &p); err != nil {
				return Requirement{}, fmt.Errorf("%s params: %w", jobType, err)
			}
		}
		r := Requirement{MinRole: api.RoleOperator, NeedConfirm: prod, Reason: "patches SQL Server (it restarts)"}
		if prod || p.Reboot == api.PatchRebootAuto || p.AllowBranchChange {
			r.MinRole = api.RoleAdmin
		}
		return r, nil

	case JobMSSQLInstall:
		// docs/mssql-install.md 5: operator in dev and stg, admin and the host name in prod
		r := Requirement{MinRole: api.RoleOperator, NeedConfirm: prod, Reason: "installs SQL Server"}
		if prod {
			r.MinRole = api.RoleAdmin
		}
		return r, nil

	case JobDiagCapture:
		return Requirement{MinRole: api.RoleOperator, Reason: "collects diagnostics (changes nothing)"}, nil

	case JobCredentialRotate, JobSecretRestore, JobCredentialReset:
		var p api.CredentialRotateParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &p); err != nil {
				return Requirement{}, fmt.Errorf("%s params: %w", jobType, err)
			}
		}
		all, ok := api.CredentialAccounts[p.Engine]
		if !ok {
			return Requirement{}, fmt.Errorf("%s: engine %q has no agent accounts", jobType, p.Engine)
		}
		for _, a := range p.Accounts {
			if !slices.Contains(all, a) {
				return Requirement{}, fmt.Errorf("%s: %s has no account %q (%v)", jobType, p.Engine, a, all)
			}
		}
		switch jobType {
		case JobCredentialReset:
			// docs/credential-reset.md 3.1: restarts the server without authentication
			if p.Engine == api.EngineMSSQL {
				return Requirement{}, fmt.Errorf("%w: credential_reset does not support mssql (runbook: single-user mode)", ErrForbidden)
			}
			return Requirement{MinRole: api.RoleAdmin, NeedConfirm: true, Reason: "resets database passwords (restarts the server)"}, nil
		case JobSecretRestore:
			r := Requirement{MinRole: api.RoleOperator, Reason: "writes local secret files from the escrow"}
			if prod {
				r.MinRole, r.NeedConfirm = api.RoleAdmin, true
			}
			return r, nil
		}
		// docs/credential-rotate.md 3.1: the agent's own login changes; prod needs its admin
		r := Requirement{MinRole: api.RoleOperator, Reason: "changes database passwords"}
		if prod {
			r.MinRole, r.NeedConfirm = api.RoleAdmin, true
		}
		return r, nil

	case JobConfigApply:
		// docs/config-apply.md 3: a restart only when the job allows it
		var p api.ConfigApplyParams
		if err := json.Unmarshal(params, &p); err != nil {
			return Requirement{}, fmt.Errorf("config_apply params: %w", err)
		}
		switch p.Engine {
		case api.EngineMySQL, api.EnginePostgreSQL, api.EngineMongoDB, api.EngineMSSQL:
		default:
			return Requirement{}, fmt.Errorf("config_apply: engine %q is not supported (mysql, postgresql, mongodb, mssql)", p.Engine)
		}
		if len(p.Set) == 0 {
			return Requirement{}, errors.New("config_apply: nothing to set")
		}
		r := Requirement{MinRole: api.RoleOperator, NeedConfirm: prod, Reason: "changes server settings"}
		if prod {
			r.MinRole = api.RoleAdmin
		}
		if p.Restart {
			r.NeedConfirm, r.Reason = true, "changes server settings and may restart it"
		}
		return r, nil

	case JobRestoreCleanup:
		return Requirement{MinRole: api.RoleOperator, NeedConfirm: prod, Reason: "deletes old data directories"}, nil
	}
	// noop, backup
	return Requirement{MinRole: api.RoleOperator}, nil
}

// RoleIn returns the caller's role in env, or "" if none.
func RoleIn(roles []api.UserRole, env api.Env) api.Role {
	for _, r := range roles {
		if r.Env == env {
			return r.Role
		}
	}
	return ""
}

// Allows reports whether have satisfies want.
func Allows(have, want api.Role) bool { return have.Rank() >= want.Rank() && want.Rank() > 0 }

// Schedulable reports whether jobType may run from a schedule. Restore and major upgrade
// change data or engines irreversibly and are always created per host, with confirm.
func Schedulable(jobType string) error {
	switch jobType {
	case JobRestore, JobMajorUpgrade, JobMongoFCV, JobEngineRemove, JobBackupDelete, JobRestoreCleanup, JobConfDelete, JobConfRestore, JobMSSQLAdopt:
		return fmt.Errorf("%s cannot be scheduled; create a job per host (not_before can delay it)", jobType)
	}
	if !knownTypes[jobType] {
		return fmt.Errorf("unknown job type %q", jobType)
	}
	return nil
}
