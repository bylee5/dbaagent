// Package opclient is the dbactl side of the operator unix-socket API (DESIGN 3.3).
package opclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Client calls the controller over its operator socket.
type Client struct{ hc *http.Client }

// New returns a client for the unix socket at path.
func New(path string) *Client {
	return &Client{hc: &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}},
	}}
}

// Error is a non-2xx answer from the controller.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("controller: %s (HTTP %d)", e.Message, e.Status) }

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	// the host part is ignored by the unix dialer
	req, err := http.NewRequestWithContext(ctx, method, "http://dba-controller"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		var e api.ErrorResponse
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &Error{Status: resp.StatusCode, Message: e.Error}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *Client) WhoAmI(ctx context.Context) (api.WhoAmI, error) {
	var out api.WhoAmI
	return out, c.do(ctx, http.MethodGet, "/v1/whoami", nil, &out)
}

func (c *Client) CreateToken(ctx context.Context, req api.CreateTokenRequest) (api.CreateTokenResponse, error) {
	var out api.CreateTokenResponse
	return out, c.do(ctx, http.MethodPost, "/v1/tokens", req, &out)
}

func (c *Client) ListAgents(ctx context.Context) ([]api.Agent, error) {
	var out []api.Agent
	return out, c.do(ctx, http.MethodGet, "/v1/agents", nil, &out)
}

func (c *Client) CreateJob(ctx context.Context, req api.CreateJobRequest) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/jobs", req, &out)
}

// JobQuery filters ListJobs; zero values mean "any".
type JobQuery struct {
	Host  string
	State api.JobState
	Run   string // schedule run ID
	Limit int
}

func (c *Client) ListJobs(ctx context.Context, f JobQuery) ([]api.Job, error) {
	q := url.Values{}
	if f.Host != "" {
		q.Set("host", f.Host)
	}
	if f.State != "" {
		q.Set("state", string(f.State))
	}
	if f.Run != "" {
		q.Set("run", f.Run)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	var out []api.Job
	return out, c.do(ctx, http.MethodGet, "/v1/jobs?"+q.Encode(), nil, &out)
}

func (c *Client) GetJob(ctx context.Context, id string) (api.JobDetail, error) {
	var out api.JobDetail
	return out, c.do(ctx, http.MethodGet, "/v1/jobs/"+url.PathEscape(id), nil, &out)
}

func (c *Client) CancelJob(ctx context.Context, id string) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/jobs/"+url.PathEscape(id)+"/cancel", nil, &out)
}

func (c *Client) SetRole(ctx context.Context, r api.UserRole) error {
	return c.do(ctx, http.MethodPut, "/v1/roles", r, nil)
}

// WaitJob polls until the job reaches a terminal state or ctx ends.
func (c *Client) WaitJob(ctx context.Context, id string, every time.Duration) (api.JobDetail, error) {
	for {
		d, err := c.GetJob(ctx, id)
		if err != nil {
			return d, err
		}
		if d.Job.State.Terminal() {
			return d, nil
		}
		select {
		case <-time.After(every):
		case <-ctx.Done():
			return d, ctx.Err()
		}
	}
}

func (c *Client) CreateSchedule(ctx context.Context, req api.CreateScheduleRequest) (api.Schedule, error) {
	var out api.Schedule
	return out, c.do(ctx, http.MethodPost, "/v1/schedules", req, &out)
}

func (c *Client) ListSchedules(ctx context.Context) ([]api.Schedule, error) {
	var out []api.Schedule
	return out, c.do(ctx, http.MethodGet, "/v1/schedules", nil, &out)
}

// GetSchedule takes a schedule ID or name.
func (c *Client) GetSchedule(ctx context.Context, key string) (api.ScheduleDetail, error) {
	var out api.ScheduleDetail
	return out, c.do(ctx, http.MethodGet, "/v1/schedules/"+url.PathEscape(key), nil, &out)
}

func (c *Client) SetScheduleEnabled(ctx context.Context, key string, enable bool) (api.Schedule, error) {
	verb := "disable"
	if enable {
		verb = "enable"
	}
	var out api.Schedule
	return out, c.do(ctx, http.MethodPost, "/v1/schedules/"+url.PathEscape(key)+"/"+verb, nil, &out)
}

func (c *Client) ListSecrets(ctx context.Context, host string) ([]api.SecretMeta, error) {
	q := url.Values{}
	if host != "" {
		q.Set("host", host)
	}
	var out []api.SecretMeta
	return out, c.do(ctx, http.MethodGet, "/v1/secrets?"+q.Encode(), nil, &out)
}

// ListCredentials lists the rotatable accounts of the managed engines with their latest escrow
// version (docs/credential-rotate.md 6); host "" means every visible host.
func (c *Client) ListCredentials(ctx context.Context, host string) ([]api.CredentialStatus, error) {
	q := url.Values{}
	if host != "" {
		q.Set("host", host)
	}
	var out []api.CredentialStatus
	return out, c.do(ctx, http.MethodGet, "/v1/credentials?"+q.Encode(), nil, &out)
}

// ReadSecret returns a secret value (admin only, audited). version 0 means the latest.
func (c *Client) ReadSecret(ctx context.Context, host, name string, version int) (api.SecretValue, error) {
	p := "/v1/secrets/" + url.PathEscape(host) + "/" + url.PathEscape(name)
	if version > 0 {
		p += "?version=" + strconv.Itoa(version)
	}
	var out api.SecretValue
	return out, c.do(ctx, http.MethodGet, p, nil, &out)
}

func (c *Client) Rekey(ctx context.Context) (api.RekeyResponse, error) {
	var out api.RekeyResponse
	return out, c.do(ctx, http.MethodPost, "/v1/vault/rekey", nil, &out)
}

func (c *Client) VaultStatus(ctx context.Context) (api.VaultStatus, error) {
	var out api.VaultStatus
	return out, c.do(ctx, http.MethodGet, "/v1/vault", nil, &out)
}

func (c *Client) VaultSeal(ctx context.Context, passphrase string, disable bool) (api.VaultStatus, error) {
	var out api.VaultStatus
	return out, c.do(ctx, http.MethodPost, "/v1/vault/seal", api.VaultSealRequest{Passphrase: passphrase, Disable: disable}, &out)
}

func (c *Client) VaultUnseal(ctx context.Context, passphrase string) (api.VaultStatus, error) {
	var out api.VaultStatus
	return out, c.do(ctx, http.MethodPost, "/v1/vault/unseal", api.VaultSealRequest{Passphrase: passphrase}, &out)
}

func (c *Client) ExportKeys(ctx context.Context, passphrase string) (api.ExportKeysResponse, error) {
	var out api.ExportKeysResponse
	return out, c.do(ctx, http.MethodPost, "/v1/vault/export", api.ExportKeysRequest{Passphrase: passphrase}, &out)
}

func (c *Client) ListCompat(ctx context.Context) ([]api.CompatRule, error) {
	var out []api.CompatRule
	return out, c.do(ctx, http.MethodGet, "/v1/compat", nil, &out)
}

func (c *Client) PutCompat(ctx context.Context, r api.CompatRule) (api.CompatRule, error) {
	var out api.CompatRule
	return out, c.do(ctx, http.MethodPut, "/v1/compat", r, &out)
}

func (c *Client) DeleteCompat(ctx context.Context, pkg, series string) error {
	return c.do(ctx, http.MethodDelete, "/v1/compat/"+url.PathEscape(pkg)+"/"+url.PathEscape(series), nil, nil)
}

// BackupQuery narrows ListBackups.
type BackupQuery struct {
	Host, Env, Engine, Status, Kind string
	Limit                           int
}

func (c *Client) ListBackups(ctx context.Context, q BackupQuery) ([]api.Backup, error) {
	v := url.Values{}
	for k, s := range map[string]string{"host": q.Host, "env": q.Env, "engine": q.Engine, "status": q.Status, "kind": q.Kind} {
		if s != "" {
			v.Set(k, s)
		}
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	var out []api.Backup
	return out, c.do(ctx, http.MethodGet, "/v1/backups?"+v.Encode(), nil, &out)
}

func (c *Client) GetBackup(ctx context.Context, id string) (api.Backup, error) {
	var out api.Backup
	return out, c.do(ctx, http.MethodGet, "/v1/backups/"+url.PathEscape(id), nil, &out)
}

// DeleteBackup deletes a manual backup's objects and marks it deleted.
func (c *Client) DeleteBackup(ctx context.Context, id string) (api.Backup, error) {
	var out api.Backup
	return out, c.do(ctx, http.MethodDelete, "/v1/backups/"+url.PathEscape(id), nil, &out)
}

// CopyBackup creates a backup_copy job: a local backup to S3 ("" the default bucket).
func (c *Client) CopyBackup(ctx context.Context, id, storage string) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/backups/"+url.PathEscape(id)+"/copy", map[string]string{"storage": storage}, &out)
}

// ListStorages lists the backup storages, the default bucket first.
func (c *Client) ListStorages(ctx context.Context) ([]api.Storage, error) {
	var out []api.Storage
	return out, c.do(ctx, http.MethodGet, "/v1/storages", nil, &out)
}

// PutStorage adds or changes a named S3 storage (admin in every env).
func (c *Client) PutStorage(ctx context.Context, st api.Storage) (api.Storage, error) {
	var out api.Storage
	return out, c.do(ctx, http.MethodPut, "/v1/storages", st, &out)
}

// DeleteStorage removes a named storage nothing uses.
func (c *Client) DeleteStorage(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/storages/"+url.PathEscape(name), nil, nil)
}

// RestorePlan checks a restore before it is created.
func (c *Client) RestorePlan(ctx context.Context, req api.RestorePlanRequest) (api.RestorePlan, error) {
	var out api.RestorePlan
	return out, c.do(ctx, http.MethodPost, "/v1/restores/plan", req, &out)
}

// Replica plans (dry) or creates a replica: three jobs, each after the one before (docs/ha.md 6).
func (c *Client) Replica(ctx context.Context, req api.ReplicaRequest, dry bool) (api.ReplicaPlan, error) {
	var out api.ReplicaPlan
	path := "/v1/replicas"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// Switchover plans (dry) or starts a switchover (docs/ha.md 7.1).
func (c *Client) Switchover(ctx context.Context, req api.SwitchoverRequest, dry bool) (api.ReplicaPlan, error) {
	var out api.ReplicaPlan
	path := "/v1/switchovers"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// FailoverBackfill plans (dry) or creates failover_backfill (docs/ha.md 7.8).
func (c *Client) FailoverBackfill(ctx context.Context, req api.FailoverBackfillRequest, dry bool) (api.ReplicaPlan, error) {
	var out api.ReplicaPlan
	path := "/v1/failover-backfills"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// MSSQLPatch plans (dry) or creates a SQL Server patch (docs/mssql-patch.md 5).
func (c *Client) MSSQLPatch(ctx context.Context, req api.MSSQLPatchRequest, dry bool) (api.MSSQLPatchPlan, error) {
	var out api.MSSQLPatchPlan
	path := "/v1/mssql/patches"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// MSSQLInstall plans (dry) or creates a SQL Server installation (docs/mssql-install.md 5).
func (c *Client) MSSQLInstall(ctx context.Context, req api.MSSQLInstallRequest, dry bool) (api.MSSQLInstallPlan, error) {
	var out api.MSSQLInstallPlan
	path := "/v1/mssql/installs"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// ReplicaRemove plans (dry) or starts removing a MongoDB member (docs/ha.md 7.3).
func (c *Client) ReplicaRemove(ctx context.Context, req api.ReplicaRemoveRequest, dry bool) (api.ReplicaPlan, error) {
	var out api.ReplicaPlan
	path := "/v1/replicas/remove"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// RollingUpgrade plans (dry) or starts a MySQL rolling major upgrade (docs/ha.md 7.5).
func (c *Client) RollingUpgrade(ctx context.Context, req api.RollingUpgradeRequest, dry bool) (api.ReplicaPlan, error) {
	var out api.ReplicaPlan
	path := "/v1/rolling-upgrades"
	if dry {
		path += "?dry_run=1"
	}
	return out, c.do(ctx, http.MethodPost, path, req, &out)
}

// ListBackupPolicies lists the stored backup policies of env ("" for all).
func (c *Client) ListBackupPolicies(ctx context.Context, env string) ([]api.BackupPolicy, error) {
	var out []api.BackupPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/backup-policies?env="+url.QueryEscape(env), nil, &out)
}

// EffectiveBackupPolicy returns the policy a host runs.
func (c *Client) EffectiveBackupPolicy(ctx context.Context, host, engine string) (api.BackupPolicy, error) {
	var out api.BackupPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/backup-policies/effective?host="+url.QueryEscape(host)+"&engine="+url.QueryEscape(engine), nil, &out)
}

// PutBackupPolicy sets the backup settings of a host.
func (c *Client) PutBackupPolicy(ctx context.Context, p api.BackupPolicy) (api.BackupPolicy, error) {
	var out api.BackupPolicy
	return out, c.do(ctx, http.MethodPut, "/v1/backup-policies", p, &out)
}

// DeleteBackupPolicy removes a stored policy.
func (c *Client) DeleteBackupPolicy(ctx context.Context, env, host, engine string) error {
	v := url.Values{"env": {env}, "host": {host}, "engine": {engine}}
	return c.do(ctx, http.MethodDelete, "/v1/backup-policies?"+v.Encode(), nil, nil)
}

// RunRetention runs backup retention now (admin in every env).
func (c *Client) RunRetention(ctx context.Context) (api.RetentionResult, error) {
	var out api.RetentionResult
	return out, c.do(ctx, http.MethodPost, "/v1/retention/run", nil, &out)
}

// ConfigQuery names a host's configuration file and a copy of it (DESIGN 8.2).
type ConfigQuery struct {
	Host, Engine string
	Path         string // a file by its path (any package); else Engine names the engine's file
	Since        string // history: RFC 3339
	At, Backup   string // show: a time or a backup id; both empty for the current copy
	From, To     string // diff: times; To empty for the current copy
	Unified      bool
}

func (q ConfigQuery) values() string {
	v := url.Values{}
	for k, s := range map[string]string{"host": q.Host, "engine": q.Engine, "path": q.Path, "since": q.Since, "at": q.At,
		"backup": q.Backup, "from": q.From, "to": q.To} {
		if s != "" {
			v.Set(k, s)
		}
	}
	if q.Unified {
		v.Set("unified", "1")
	}
	return v.Encode()
}

// ConfigHistory lists the changes of a host's configuration file, oldest first.
func (c *Client) ConfigHistory(ctx context.Context, q ConfigQuery) ([]api.ConfigEntry, error) {
	var out []api.ConfigEntry
	return out, c.do(ctx, http.MethodGet, "/v1/config/history?"+q.values(), nil, &out)
}

// ConfigShow reads one copy (secrets masked).
func (c *Client) ConfigShow(ctx context.Context, q ConfigQuery) (api.ConfigSnapshot, error) {
	var out api.ConfigSnapshot
	return out, c.do(ctx, http.MethodGet, "/v1/config/show?"+q.values(), nil, &out)
}

// ConfigDiff compares two copies.
func (c *Client) ConfigDiff(ctx context.Context, q ConfigQuery) (api.ConfigDiff, error) {
	var out api.ConfigDiff
	return out, c.do(ctx, http.MethodGet, "/v1/config/diff?"+q.values(), nil, &out)
}

// ---------- conf backup (docs/conf-backup-redesign.md) ----------

// ListConfFiles lists the files of a host the controller has copies of.
func (c *Client) ListConfFiles(ctx context.Context, host string) ([]api.ConfFile, error) {
	var out []api.ConfFile
	return out, c.do(ctx, http.MethodGet, "/v1/conf/files?host="+url.QueryEscape(host), nil, &out)
}

// ListConfPolicies lists every server's conf policy ("" host for all).
func (c *Client) ListConfPolicies(ctx context.Context, host string) ([]api.ConfPolicy, error) {
	var out []api.ConfPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/conf-policies?host="+url.QueryEscape(host), nil, &out)
}

// PutConfPolicy sets a server's conf policy.
func (c *Client) PutConfPolicy(ctx context.Context, p api.ConfPolicy) (api.ConfPolicy, error) {
	var out api.ConfPolicy
	return out, c.do(ctx, http.MethodPut, "/v1/conf-policies", p, &out)
}

// ApplyConfPolicy sets some fields of a conf policy on several servers.
func (c *Client) ApplyConfPolicy(ctx context.Context, req api.ConfPolicyApply) ([]api.ConfPolicy, error) {
	var out []api.ConfPolicy
	return out, c.do(ctx, http.MethodPost, "/v1/conf-policies/apply", req, &out)
}

// CreateConfBackup takes a manual conf backup of a server.
func (c *Client) CreateConfBackup(ctx context.Context, host, note string) (api.ConfSet, error) {
	var out api.ConfSet
	return out, c.do(ctx, http.MethodPost, "/v1/conf/backups", api.ConfBackupRequest{Hostname: host, Note: note}, &out)
}

// RestoreConf writes a file back from one of its copies (a conf_restore job).
func (c *Client) RestoreConf(ctx context.Context, req api.ConfRestoreRequest) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/conf/restores", req, &out)
}

// ListConfBackups lists manual conf backups ("" host for all); deleted ones too when asked.
func (c *Client) ListConfBackups(ctx context.Context, host string, deleted bool) ([]api.ConfSet, error) {
	v := url.Values{"host": {host}}
	if deleted {
		v.Set("deleted", "1")
	}
	var out []api.ConfSet
	return out, c.do(ctx, http.MethodGet, "/v1/conf/backups?"+v.Encode(), nil, &out)
}

// GetConfBackup reads a manual conf backup with its copies.
func (c *Client) GetConfBackup(ctx context.Context, id string) (api.ConfSet, error) {
	var out api.ConfSet
	return out, c.do(ctx, http.MethodGet, "/v1/conf/backups/"+url.PathEscape(id), nil, &out)
}

// DeleteConfBackup deletes a manual conf backup and its copies.
func (c *Client) DeleteConfBackup(ctx context.Context, id string) (api.ConfSet, error) {
	var out api.ConfSet
	return out, c.do(ctx, http.MethodDelete, "/v1/conf/backups/"+url.PathEscape(id), nil, &out)
}

// ---------- web accounts and audit (docs/webui.md 4.1, 7) ----------

func (c *Client) ListWebUsers(ctx context.Context) ([]api.WebUser, error) {
	var out []api.WebUser
	return out, c.do(ctx, http.MethodGet, "/v1/web/users", nil, &out)
}

func (c *Client) CreateWebUser(ctx context.Context, user string) (api.WebUserPassword, error) {
	var out api.WebUserPassword
	return out, c.do(ctx, http.MethodPost, "/v1/web/users", api.WebUserRequest{User: user}, &out)
}

func (c *Client) ResetWebUser(ctx context.Context, user string, totp bool) (api.WebUserPassword, error) {
	var out api.WebUserPassword
	return out, c.do(ctx, http.MethodPost, "/v1/web/users/"+url.PathEscape(user)+"/reset", api.WebUserResetRequest{TOTP: totp}, &out)
}

func (c *Client) SetWebUserDisabled(ctx context.Context, user string, disabled bool) error {
	verb := "enable"
	if disabled {
		verb = "disable"
	}
	return c.do(ctx, http.MethodPost, "/v1/web/users/"+url.PathEscape(user)+"/"+verb, nil, nil)
}

// AuditQuery filters ListAudit; zero values mean "any".
type AuditQuery struct {
	Actor, Action, Target string
	Env                   api.Env
	Since, Until          time.Time
	Before                int64
	Limit                 int
}

func (c *Client) ListAudit(ctx context.Context, q AuditQuery) ([]api.AuditEntry, error) {
	v := url.Values{}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	set("actor", q.Actor)
	set("action", q.Action)
	set("target", q.Target)
	set("env", string(q.Env))
	if !q.Since.IsZero() {
		v.Set("since", q.Since.Format(time.RFC3339))
	}
	if !q.Until.IsZero() {
		v.Set("until", q.Until.Format(time.RFC3339))
	}
	if q.Before > 0 {
		v.Set("before", strconv.FormatInt(q.Before, 10))
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	var out []api.AuditEntry
	return out, c.do(ctx, http.MethodGet, "/v1/audit?"+v.Encode(), nil, &out)
}

// AlertQuery narrows ListAlerts. Env is prod, stg, dev or global.
type AlertQuery struct {
	Env, Severity, Status, Text string
	Since, Until                time.Time
	Before                      int64
	Limit                       int
}

// AlertSummaries reads the model summaries of an alert (log-collection.md 10). The prompt is
// empty for prod rows unless the caller is a prod operator.
func (c *Client) AlertSummaries(ctx context.Context, id int64) ([]api.AlertSummary, error) {
	var out []api.AlertSummary
	return out, c.do(ctx, http.MethodGet, "/v1/alerts/"+strconv.FormatInt(id, 10)+"/summaries", nil, &out)
}

// ListAlerts reads the alert log, newest first (DESIGN 9.6).
func (c *Client) ListAlerts(ctx context.Context, q AlertQuery) ([]api.AlertRecord, error) {
	v := url.Values{}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	set("env", q.Env)
	set("severity", q.Severity)
	set("status", q.Status)
	set("q", q.Text)
	if !q.Since.IsZero() {
		v.Set("since", q.Since.Format(time.RFC3339))
	}
	if !q.Until.IsZero() {
		v.Set("until", q.Until.Format(time.RFC3339))
	}
	if q.Before > 0 {
		v.Set("before", strconv.FormatInt(q.Before, 10))
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	var out []api.AlertRecord
	return out, c.do(ctx, http.MethodGet, "/v1/alerts?"+v.Encode(), nil, &out)
}

// AlertKinds lists the kinds of controller alerts (DESIGN 9.7).
func (c *Client) AlertKinds(ctx context.Context) ([]api.AlertKind, error) {
	var out []api.AlertKind
	return out, c.do(ctx, http.MethodGet, "/v1/alerts/kinds", nil, &out)
}

// AlertRules lists the alert rules.
func (c *Client) AlertRules(ctx context.Context) ([]api.AlertRule, error) {
	var out []api.AlertRule
	return out, c.do(ctx, http.MethodGet, "/v1/alerts/rules", nil, &out)
}

// PutAlertRule creates or replaces a rule.
func (c *Client) PutAlertRule(ctx context.Context, r api.AlertRule) (api.AlertRule, error) {
	var out api.AlertRule
	return out, c.do(ctx, http.MethodPut, "/v1/alerts/rules", r, &out)
}

// DeleteAlertRule removes a rule: the kind follows the env's default again.
func (c *Client) DeleteAlertRule(ctx context.Context, env, kind string) error {
	return c.do(ctx, http.MethodDelete, "/v1/alerts/rules?"+url.Values{"env": {env}, "kind": {kind}}.Encode(), nil, nil)
}

// PlanChange plans a server change without creating it (docs/server-edit.md 5).
func (c *Client) PlanChange(ctx context.Context, req api.ChangeRequest) (api.ChangePlan, error) {
	var out api.ChangePlan
	return out, c.do(ctx, http.MethodPost, "/v1/changes?dry_run=1", req, &out)
}

func (c *Client) CreateChange(ctx context.Context, req api.ChangeRequest) (api.Change, error) {
	var out api.Change
	return out, c.do(ctx, http.MethodPost, "/v1/changes", req, &out)
}

func (c *Client) GetChange(ctx context.Context, id string) (api.Change, error) {
	var out api.Change
	return out, c.do(ctx, http.MethodGet, "/v1/changes/"+url.PathEscape(id), nil, &out)
}

// ListChanges lists changes newest first; host "" lists all, active only unfinished ones.
func (c *Client) ListChanges(ctx context.Context, host string, active bool, limit int) ([]api.Change, error) {
	q := url.Values{}
	if host != "" {
		q.Set("host", host)
	}
	if active {
		q.Set("active", "1")
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []api.Change
	return out, c.do(ctx, http.MethodGet, "/v1/changes?"+q.Encode(), nil, &out)
}

func (c *Client) CancelChange(ctx context.Context, id string) (api.Change, error) {
	var out api.Change
	return out, c.do(ctx, http.MethodPost, "/v1/changes/"+url.PathEscape(id)+"/cancel", nil, &out)
}

// DatadogStatus says whether the Datadog API key is set and the site agents report to.
func (c *Client) DatadogStatus(ctx context.Context) (api.DatadogStatus, error) {
	var out api.DatadogStatus
	return out, c.do(ctx, http.MethodGet, "/v1/datadog", nil, &out)
}

// SetDatadogKey stores a new version of the Datadog API key (admin in every env).
func (c *Client) SetDatadogKey(ctx context.Context, key string) (api.DatadogStatus, error) {
	var out api.DatadogStatus
	return out, c.do(ctx, http.MethodPut, "/v1/datadog/key", api.PutSecretRequest{Value: key}, &out)
}

// PlanRollout plans a rollout without creating it (docs/package-view.md 6).
func (c *Client) PlanRollout(ctx context.Context, req api.RolloutRequest) (api.RolloutPlan, error) {
	var out api.RolloutPlan
	return out, c.do(ctx, http.MethodPost, "/v1/rollouts?dry_run=1", req, &out)
}

func (c *Client) CreateRollout(ctx context.Context, req api.RolloutRequest) (api.Rollout, error) {
	var out api.Rollout
	return out, c.do(ctx, http.MethodPost, "/v1/rollouts", req, &out)
}

func (c *Client) GetRollout(ctx context.Context, id string) (api.Rollout, error) {
	var out api.Rollout
	return out, c.do(ctx, http.MethodGet, "/v1/rollouts/"+url.PathEscape(id), nil, &out)
}

// ListRollouts lists rollouts newest first; active only the running ones.
func (c *Client) ListRollouts(ctx context.Context, active bool, limit int) ([]api.Rollout, error) {
	q := url.Values{}
	if active {
		q.Set("active", "1")
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []api.Rollout
	return out, c.do(ctx, http.MethodGet, "/v1/rollouts?"+q.Encode(), nil, &out)
}

func (c *Client) CancelRollout(ctx context.Context, id string) (api.Rollout, error) {
	var out api.Rollout
	return out, c.do(ctx, http.MethodPost, "/v1/rollouts/"+url.PathEscape(id)+"/cancel", nil, &out)
}

// Maintenance returns a server's maintenance card: window, automatic upgrade and pending
// maintenance (docs/server-maintenance.md 3, 4).
func (c *Client) Maintenance(ctx context.Context, host string) (api.MaintenanceInfo, error) {
	var out api.MaintenanceInfo
	return out, c.do(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(host)+"/maintenance", nil, &out)
}

// Versions returns a server's version lists from its inventory.
func (c *Client) Versions(ctx context.Context, host string) ([]api.VersionList, error) {
	var out []api.VersionList
	return out, c.do(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(host)+"/versions", nil, &out)
}

// SetAutoUpgrade sets a server's automatic minor upgrade: on, off or env.
func (c *Client) SetAutoUpgrade(ctx context.Context, host, mode string) (api.MaintenanceInfo, error) {
	var out api.MaintenanceInfo
	return out, c.do(ctx, http.MethodPut, "/v1/agents/"+url.PathEscape(host)+"/auto-upgrade", api.AutoUpgradeRequest{Mode: mode}, &out)
}

// EnvAutoUpgrade lists the envs' defaults.
func (c *Client) EnvAutoUpgrade(ctx context.Context) ([]api.EnvAutoUpgrade, error) {
	var out []api.EnvAutoUpgrade
	return out, c.do(ctx, http.MethodGet, "/v1/auto-upgrade", nil, &out)
}

// SetEnvAutoUpgrade sets an env's default (admin in that env).
func (c *Client) SetEnvAutoUpgrade(ctx context.Context, env api.Env, on bool) (api.EnvAutoUpgrade, error) {
	var out api.EnvAutoUpgrade
	return out, c.do(ctx, http.MethodPut, "/v1/envs/"+url.PathEscape(string(env))+"/auto-upgrade", api.EnvAutoUpgrade{Enabled: on}, &out)
}

func (c *Client) Recommendations(ctx context.Context) ([]api.Recommendation, error) {
	var out []api.Recommendation
	return out, c.do(ctx, http.MethodGet, "/v1/recommendations", nil, &out)
}

// Recommend sets the recommended version of a program (admin in every env).
func (c *Client) Recommend(ctx context.Context, req api.RecommendRequest) (api.Recommendation, error) {
	var out api.Recommendation
	return out, c.do(ctx, http.MethodPut, "/v1/recommendations", req, &out)
}

func (c *Client) ClearRecommendation(ctx context.Context, program, repo string) error {
	return c.do(ctx, http.MethodDelete, "/v1/recommendations/"+url.PathEscape(program)+"/"+url.PathEscape(repo), nil, nil)
}

// SetMaintenance sets a server's maintenance window; "" restores the default.
func (c *Client) SetMaintenance(ctx context.Context, host, window string) (map[string]string, error) {
	var out map[string]string
	return out, c.do(ctx, http.MethodPut, "/v1/agents/"+url.PathEscape(host)+"/maintenance", api.MaintenanceRequest{Window: window}, &out)
}

// ---------- diagnostic capture (docs/diag.md 7.2) ----------

// DiagFilter narrows ListDiagCaptures; From and To are RFC3339.
type DiagFilter struct {
	Env, Host, Engine, Trigger, Status, From, To string
	Limit                                        int
}

func (c *Client) ListDiagCaptures(ctx context.Context, f DiagFilter) ([]api.DiagCapture, error) {
	q := url.Values{}
	for k, v := range map[string]string{"env": f.Env, "host": f.Host, "engine": f.Engine, "trigger": f.Trigger, "status": f.Status, "from": f.From, "to": f.To} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	var out []api.DiagCapture
	return out, c.do(ctx, http.MethodGet, "/v1/diag/captures?"+q.Encode(), nil, &out)
}

func (c *Client) GetDiagCapture(ctx context.Context, id string) (api.DiagCapture, error) {
	var out api.DiagCapture
	return out, c.do(ctx, http.MethodGet, "/v1/diag/captures/"+url.PathEscape(id), nil, &out)
}

func (c *Client) CreateDiagCapture(ctx context.Context, req api.DiagCaptureRequest) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/diag/captures", req, &out)
}

func (c *Client) DeleteDiagCapture(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v1/diag/captures/"+url.PathEscape(id), nil, nil)
}

func (c *Client) SearchDiagCapture(ctx context.Context, id, pattern, file string, context int) ([]api.DiagSearchFile, error) {
	q := url.Values{"q": {pattern}, "context": {strconv.Itoa(context)}}
	if file != "" {
		q.Set("file", file)
	}
	var out []api.DiagSearchFile
	return out, c.do(ctx, http.MethodGet, "/v1/diag/captures/"+url.PathEscape(id)+"/search?"+q.Encode(), nil, &out)
}

// DiagFile writes a file of a capture (page > 0: that TS page) to w.
func (c *Client) DiagFile(ctx context.Context, id, name string, page int, w io.Writer) error {
	p := "/v1/diag/captures/" + url.PathEscape(id) + "/files/" + url.PathEscape(name)
	if page > 0 {
		p += "?page=" + strconv.Itoa(page)
	}
	return c.stream(ctx, p, w)
}

// DiagDownload writes the capture's tar.gz to w.
func (c *Client) DiagDownload(ctx context.Context, id string, w io.Writer) error {
	return c.stream(ctx, "/v1/diag/captures/"+url.PathEscape(id)+"/download", w)
}

func (c *Client) ListDiagPolicies(ctx context.Context, host string) ([]api.DiagPolicy, error) {
	var out []api.DiagPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/diag/policies?host="+url.QueryEscape(host), nil, &out)
}

func (c *Client) GetDiagPolicy(ctx context.Context, host, engine string) (api.DiagPolicy, error) {
	var out api.DiagPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/diag/policies/"+url.PathEscape(host)+"?engine="+url.QueryEscape(engine), nil, &out)
}

func (c *Client) PutDiagPolicy(ctx context.Context, p api.DiagPolicy) (api.DiagPolicy, error) {
	var out api.DiagPolicy
	return out, c.do(ctx, http.MethodPut, "/v1/diag/policies/"+url.PathEscape(p.Hostname)+"?engine="+url.QueryEscape(p.Engine), p, &out)
}

// ListLogPolicies lists every server's log policy, or one server's (docs/log-collection.md 5.4).
func (c *Client) ListLogPolicies(ctx context.Context, host string) ([]api.LogPolicy, error) {
	var out []api.LogPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/log-policies?host="+url.QueryEscape(host), nil, &out)
}

func (c *Client) GetLogPolicy(ctx context.Context, host string) (api.LogPolicy, error) {
	var out api.LogPolicy
	return out, c.do(ctx, http.MethodGet, "/v1/log-policies/"+url.PathEscape(host), nil, &out)
}

func (c *Client) PutLogPolicy(ctx context.Context, p api.LogPolicy) (api.LogPolicy, error) {
	var out api.LogPolicy
	return out, c.do(ctx, http.MethodPut, "/v1/log-policies/"+url.PathEscape(p.Hostname), p, &out)
}

// ListLogStatus lists the log source states agents reported.
func (c *Client) ListLogStatus(ctx context.Context, host string) ([]api.LogStatus, error) {
	var out []api.LogStatus
	return out, c.do(ctx, http.MethodGet, "/v1/log-status?host="+url.QueryEscape(host), nil, &out)
}

// LogSecrets says which ClickHouse passwords are in the vault (never the values).
func (c *Client) LogSecrets(ctx context.Context) ([]api.LogSecretStatus, error) {
	var out []api.LogSecretStatus
	return out, c.do(ctx, http.MethodGet, "/v1/log/secrets", nil, &out)
}

// SetLogSecret stores a new version of a ClickHouse password.
func (c *Client) SetLogSecret(ctx context.Context, name, value string) ([]api.LogSecretStatus, error) {
	var out []api.LogSecretStatus
	return out, c.do(ctx, http.MethodPut, "/v1/log/secrets/"+url.PathEscape(name), api.PutSecretRequest{Value: value}, &out)
}

// ListLogSources lists the remote log sources (docs/log-collection.md 3.6, 5.4).
func (c *Client) ListLogSources(ctx context.Context) ([]api.LogSource, error) {
	var out []api.LogSource
	return out, c.do(ctx, http.MethodGet, "/v1/log-sources", nil, &out)
}

func (c *Client) GetLogSource(ctx context.Context, name string) (api.LogSource, error) {
	var out api.LogSource
	return out, c.do(ctx, http.MethodGet, "/v1/log-sources/"+url.PathEscape(name), nil, &out)
}

// PutLogSource adds or replaces a remote source.
func (c *Client) PutLogSource(ctx context.Context, src api.LogSource) (api.LogSource, error) {
	var out api.LogSource
	return out, c.do(ctx, http.MethodPut, "/v1/log-sources/"+url.PathEscape(src.Name), src, &out)
}

// CheckLogSource sends a log_source_check job for src to its collector (7.4).
func (c *Client) CheckLogSource(ctx context.Context, src api.LogSource) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/log-sources/"+url.PathEscape(src.Name)+"/check", src, &out)
}

// BrowseLogSources sends a log_source_browse job: the collector lists what is at a place (9 ②).
func (c *Client) BrowseLogSources(ctx context.Context, req api.LogBrowseRequest) (api.Job, error) {
	var out api.Job
	return out, c.do(ctx, http.MethodPost, "/v1/log-sources/browse", req, &out)
}

func (c *Client) DeleteLogSource(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/log-sources/"+url.PathEscape(name), nil, nil)
}

// ListLogHostMap lists the env and engine given to EC2 servers without dba-agent (3.5.1).
func (c *Client) ListLogHostMap(ctx context.Context) ([]api.LogHostMap, error) {
	var out []api.LogHostMap
	return out, c.do(ctx, http.MethodGet, "/v1/log-host-map", nil, &out)
}

func (c *Client) PutLogHostMap(ctx context.Context, h api.LogHostMap) (api.LogHostMap, error) {
	var out api.LogHostMap
	return out, c.do(ctx, http.MethodPut, "/v1/log-host-map/"+url.PathEscape(h.Hostname), h, &out)
}

func (c *Client) DeleteLogHostMap(ctx context.Context, host string) error {
	return c.do(ctx, http.MethodDelete, "/v1/log-host-map/"+url.PathEscape(host), nil, nil)
}

// ListLogCollectors lists the collector agents (7.3).
func (c *Client) ListLogCollectors(ctx context.Context) ([]api.LogCollector, error) {
	var out []api.LogCollector
	return out, c.do(ctx, http.MethodGet, "/v1/log-collector", nil, &out)
}

func (c *Client) SetLogCollector(ctx context.Context, host string) (api.LogCollector, error) {
	var out api.LogCollector
	return out, c.do(ctx, http.MethodPut, "/v1/log-collector", api.LogCollector{Hostname: host}, &out)
}

func (c *Client) DeleteLogCollector(ctx context.Context, host string) error {
	return c.do(ctx, http.MethodDelete, "/v1/log-collector/"+url.PathEscape(host), nil, nil)
}

// stream copies a GET answer to w without the client's whole-request timeout.
func (c *Client) stream(ctx context.Context, path string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://dba-controller"+path, nil)
	if err != nil {
		return err
	}
	hc := *c.hc
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var e api.ErrorResponse
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &Error{Status: resp.StatusCode, Message: e.Error}
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// LogQuery runs one of the log searches (docs/log-collection.md 5.4): what is search, slow,
// queries or changes; q holds its filters.
func (c *Client) LogQuery(ctx context.Context, what string, q url.Values) (api.LogQueryResult, error) {
	var out api.LogQueryResult
	return out, c.do(ctx, http.MethodGet, "/v1/logs/"+url.PathEscape(what)+"?"+q.Encode(), nil, &out)
}

// ListLogAuthExceptions lists the login-failure exceptions (11.4).
func (c *Client) ListLogAuthExceptions(ctx context.Context) ([]api.LogAuthException, error) {
	var out []api.LogAuthException
	return out, c.do(ctx, http.MethodGet, "/v1/log-auth-exceptions", nil, &out)
}

func (c *Client) AddLogAuthException(ctx context.Context, req api.LogAuthExceptionRequest) (api.LogAuthException, error) {
	var out api.LogAuthException
	return out, c.do(ctx, http.MethodPost, "/v1/log-auth-exceptions", req, &out)
}

func (c *Client) DeleteLogAuthException(ctx context.Context, id int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/v1/log-auth-exceptions/%d", id), nil, nil)
}

// Mask sets (docs/masking.md 2).

func (c *Client) ListMaskSets(ctx context.Context) ([]api.MaskSet, error) {
	var out []api.MaskSet
	return out, c.do(ctx, http.MethodGet, "/v1/mask-sets", nil, &out)
}

func (c *Client) GetMaskSet(ctx context.Context, name string) (api.MaskSet, error) {
	var out api.MaskSet
	return out, c.do(ctx, http.MethodGet, "/v1/mask-sets/"+url.PathEscape(name), nil, &out)
}

func (c *Client) PutMaskSet(ctx context.Context, m api.MaskSet) (api.MaskSet, error) {
	var out api.MaskSet
	return out, c.do(ctx, http.MethodPut, "/v1/mask-sets/"+url.PathEscape(m.Name), m, &out)
}

func (c *Client) DeleteMaskSet(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/mask-sets/"+url.PathEscape(name), nil, nil)
}
