package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
)

func backupCmd() *cobra.Command {
	c := &cobra.Command{Use: "backup", Short: "Backups in S3 or on the host: automatic and manual (docs/backup-redesign.md)"}

	var q opclient.BackupQuery
	list := &cobra.Command{
		Use:   "list [--host <host>] [--env <env>]",
		Short: "List backups, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			bs, err := cl().ListBackups(cmd.Context(), q)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(bs)
			}
			w := table()
			fmt.Fprintln(w, "ID\tHOST\tENV\tENGINE\tKIND\tMETHOD\tSTATUS\tCOPIES\tSTARTED\tTOOK\tSTORED\tPITR FROM\tVERIFIED\tNOTE")
			for _, b := range bs {
				m := b.Manifest
				took := "-"
				if !m.FinishedAt.IsZero() {
					took = m.FinishedAt.Sub(m.StartedAt).Round(time.Second).String()
				}
				pitr := "-"
				if m.Consistent && m.Position.BinlogFile != "" {
					pitr = fmt.Sprintf("%s:%d", m.Position.BinlogFile, m.Position.BinlogPos)
				}
				note := m.Note
				if b.CreatedBy != "" {
					note = b.CreatedBy + ": " + note
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s/%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", b.ID, m.Hostname, m.Env, m.Engine, m.KindOf(),
					m.MethodOf(), m.LevelOf(), b.Status, copiesOf(m), ts(&m.StartedAt), took, sizeOf(m.StoredBytes), pitr, ts(b.VerifiedAt), note)
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&q.Host, "host", "", "only this host")
	list.Flags().StringVar(&q.Env, "env", "", "only this env")
	list.Flags().StringVar(&q.Status, "status", "", "ok, failed or deleted")
	list.Flags().StringVar(&q.Kind, "kind", "", "auto or manual")
	list.Flags().IntVar(&q.Limit, "limit", 50, "at most this many")

	get := &cobra.Command{
		Use:   "get <backup-id>",
		Short: "Show a backup and its manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := cl().GetBackup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return printJSON(b)
		},
	}

	var host, runEngine, note, method, location, storage, localPath string
	var threads int
	var inconsistent, wait bool
	run := &cobra.Command{
		Use:   "run --host <host> --note <why>",
		Short: "Take a manual backup now (a backup job)",
		Long: `Creates a backup job. The backup is manual: it has no retention and stays until
"dbactl backup delete" removes it. Use it before risky changes; update jobs do not take one
themselves. Works whether or not the host's automatic backups are on. A manual backup is
always full: incrementals are taken only by the automatic backups (policy --mode incremental).

--location s3 (the default bucket, or --storage <name>), local (--local-path on the host) or
both (local first, then a copy to S3). A local-only backup is lost with the host.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, _ := json.Marshal(api.BackupParams{Engine: runEngine, Threads: threads, Inconsistent: inconsistent, Method: method,
				Note: note, Location: location, Storage: storage, LocalPath: localPath})
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: host, Type: "backup", Params: params})
			if err != nil {
				return err
			}
			if !wait {
				fmt.Println(j.ID)
				return nil
			}
			d, err := cl().WaitJob(cmd.Context(), j.ID, 2*time.Second)
			if err != nil {
				return err
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			var m api.Manifest
			_ = json.Unmarshal(d.Job.Result, &m)
			fmt.Printf("backup %s: %s %s (%s)\n", m.BackupID, copiesOf(m), m.Prefix, sizeOf(m.StoredBytes))
			if d.Job.Message != "" {
				fmt.Println(d.Job.Message)
			}
			return nil
		},
	}
	run.Flags().StringVar(&host, "host", "", "host to back up")
	run.Flags().StringVar(&runEngine, "engine", api.EngineMySQL, "mysql, mongodb, mssql or postgresql")
	run.Flags().IntVar(&threads, "threads", 0, "dump threads (default 4)")
	run.Flags().BoolVar(&inconsistent, "inconsistent", false, "no global read lock (not in prod; no PITR)")
	run.Flags().BoolVar(&wait, "wait", false, "wait for the job and print the backup")
	run.Flags().StringVar(&note, "note", "", "why the backup is taken (required)")
	run.Flags().StringVar(&method, "method", api.MethodLogical, "logical (mysqlsh, mongodump, pg_dump) or physical (XtraBackup for MySQL, pg_basebackup for PostgreSQL)")
	run.Flags().StringVar(&location, "location", api.LocationS3, "s3, local or both")
	run.Flags().StringVar(&storage, "storage", "", "named S3 storage (dbactl storage list; default bucket if empty)")
	run.Flags().StringVar(&localPath, "local-path", "", "local directory on the host (default /backup)")
	_ = run.MarkFlagRequired("host")
	_ = run.MarkFlagRequired("note")

	del := &cobra.Command{
		Use:   "delete <backup-id>",
		Short: "Delete a backup (manual: operator, admin in prod; automatic: admin)",
		Long: `Deletes the backup's S3 copies; its local copies are deleted by a backup_delete job on the host.
Retention deletes automatic backups; deleting one by hand needs admin.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := cl().DeleteBackup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if b.Status != api.BackupDeleted {
				fmt.Printf("backup %s: S3 copies deleted; a backup_delete job on %s deletes the local copies (dbactl job list --host %s)\n",
					b.ID, b.Manifest.Hostname, b.Manifest.Hostname)
				return nil
			}
			fmt.Printf("backup %s deleted by %s\n", b.ID, b.DeletedBy)
			return nil
		},
	}

	var copyStorage string
	cp := &cobra.Command{
		Use:   "copy <backup-id> [--storage <name>]",
		Short: "Copy a local backup to S3 (a backup_copy job on its host)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			j, err := cl().CopyBackup(cmd.Context(), args[0], copyStorage)
			if err != nil {
				return err
			}
			fmt.Println(j.ID)
			return nil
		},
	}
	cp.Flags().StringVar(&copyStorage, "storage", "", "named S3 storage (default bucket if empty)")

	retention := &cobra.Command{
		Use:   "retention",
		Short: "Run retention now (the controller runs it daily; admin in every env)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := cl().RunRetention(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(r)
			}
			fmt.Printf("deleted %d backup(s), %d binlog/oplog object(s) and %d config copies; %d backup(s) kept\n", r.Backups, r.BinlogObjects, r.ConfigObjects, r.Kept)
			return nil
		},
	}

	c.AddCommand(list, get, run, del, cp, policyCmd(), retention)
	return c
}

func policyCmd() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "Backup settings per server: automatic backups and PITR (the agents run them, D5)"}

	var env string
	list := &cobra.Command{
		Use:   "list [--env <env>]",
		Short: "List servers with settings (the others have automatic backups and PITR off)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ps, err := cl().ListBackupPolicies(cmd.Context(), env)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(ps)
			}
			printPolicies(ps)
			return nil
		},
	}
	list.Flags().StringVar(&env, "env", "", "only this env")

	var showEngine string
	show := &cobra.Command{
		Use:   "show <host>",
		Short: "Show the settings a host runs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := cl().EffectiveBackupPolicy(cmd.Context(), args[0], showEngine)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(p)
			}
			printPolicies([]api.BackupPolicy{p})
			return nil
		},
	}
	show.Flags().StringVar(&showEngine, "engine", api.EngineMySQL, "mysql, mongodb, mssql or postgresql")

	var p api.BackupPolicy
	var pEnv string
	var disabled bool
	set := &cobra.Command{
		Use:   "set --env <env> --host <host> [flags]",
		Short: "Set a server's backup settings",
		Long: `Sets every field: flags left out take the default (logical full, daily 03:00
Asia/Seoul, 4 threads, keep 7 daily / 4 weekly / 12 monthly, PITR off, binlogs 7 days).
Automatic backups are turned on unless --disabled. Turning automatic backups or PITR off in prod
needs admin.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p.Enabled, p.Env = !disabled, api.Env(pEnv)
			out, err := cl().PutBackupPolicy(cmd.Context(), p)
			if err != nil {
				return err
			}
			printPolicies([]api.BackupPolicy{out})
			return nil
		},
	}
	d := api.DefaultBackupPolicy("", api.EngineMySQL)
	sf := set.Flags()
	sf.StringVar(&pEnv, "env", "", "env of the server")
	sf.StringVar(&p.Hostname, "host", "", "the server")
	sf.StringVar(&p.Engine, "engine", d.Engine, "mysql, mongodb, mssql or postgresql")
	sf.StringVar(&p.Method, "method", "", "logical or physical (default: physical for postgresql, native for mssql, logical for the others)")
	sf.StringVar(&p.Mode, "mode", d.Mode, "full, or incremental (physical only)")
	sf.StringVar(&p.IncrCron, "incr-cron", d.IncrCron, "incremental: when to take incrementals (--cron takes the fulls)")
	sf.IntVar(&p.IncrMax, "incr-max", d.IncrMax, "incremental: incrementals before the next full")
	sf.StringVar(&p.Location, "location", d.Location, "s3, local or both")
	sf.StringVar(&p.Storage, "storage", "", "named S3 storage (default bucket if empty)")
	sf.StringVar(&p.LocalPath, "local-path", d.LocalPath, "local directory on the host")
	sf.IntVar(&p.LocalKeep, "local-keep", d.LocalKeep, "full chains to keep locally (the agent prunes)")
	sf.IntVar(&p.LocalMaxGB, "local-max-gb", 0, "cap of the engine's automatic backups in --local-path, GB: past it the oldest go, never the newest full chain (0 no cap)")
	sf.BoolVar(&p.PITR, "pitr", false, "ship binary logs (oplogs) for point-in-time restores")
	sf.StringVar(&p.Cron, "cron", d.Cron, "when, in --tz (5 or 6 fields, or @daily)")
	sf.StringVar(&p.TZ, "tz", d.TZ, "time zone of --cron")
	sf.IntVar(&p.Threads, "threads", d.Threads, "dump threads")
	sf.IntVar(&p.Retention.Daily, "keep-daily", d.Retention.Daily, "daily backups to keep")
	sf.IntVar(&p.Retention.Weekly, "keep-weekly", d.Retention.Weekly, "weekly backups to keep")
	sf.IntVar(&p.Retention.Monthly, "keep-monthly", d.Retention.Monthly, "monthly backups to keep")
	sf.IntVar(&p.BinlogDays, "binlog-days", d.BinlogDays, "days of binlogs to keep for PITR")
	sf.BoolVar(&disabled, "disabled", false, "no automatic backups (retention still applies)")
	_ = set.MarkFlagRequired("env")
	_ = set.MarkFlagRequired("host")

	var uEnv, uHost, uEngine string
	unset := &cobra.Command{
		Use:   "unset --env <env> --host <host>",
		Short: "Reset a server's settings to the default: automatic backups and PITR off",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cl().DeleteBackupPolicy(cmd.Context(), uEnv, uHost, uEngine)
		},
	}
	unset.Flags().StringVar(&uEnv, "env", "", "env of the server")
	unset.Flags().StringVar(&uHost, "host", "", "the server")
	unset.Flags().StringVar(&uEngine, "engine", api.EngineMySQL, "mysql, mongodb, mssql or postgresql")
	_ = unset.MarkFlagRequired("env")
	_ = unset.MarkFlagRequired("host")

	c.AddCommand(list, show, set, unset)
	return c
}

func printPolicies(ps []api.BackupPolicy) {
	w := table()
	fmt.Fprintln(w, "ENV\tHOST\tENGINE\tAUTO\tMETHOD\tCRON\tTZ\tTHREADS\tKEEP D/W/M\tLOCATION\tPITR\tBINLOG DAYS\tBY")
	for _, p := range ps {
		by := p.UpdatedBy
		if by == "" {
			by = "(default)"
		}
		cron := p.Cron
		if p.Mode == api.LevelIncremental && p.IncrCron != "" {
			cron += " (incr " + p.IncrCron + ")"
		}
		loc := p.Location
		if loc == "" {
			loc = api.LocationS3
		}
		if loc != api.LocationLocal {
			loc += ":" + orElse(p.Storage, api.DefaultStorage)
		}
		if loc != api.LocationS3+":"+api.DefaultStorage && p.LocalPath != "" {
			loc += fmt.Sprintf(" %s(%d", p.LocalPath, p.LocalKeep)
			if p.LocalMaxGB > 0 {
				loc += fmt.Sprintf(", max %dGB", p.LocalMaxGB)
			}
			loc += ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s/%s\t%s\t%s\t%d\t%d/%d/%d\t%s\t%s\t%d\t%s\n", p.Env, p.Hostname, p.Engine, yesNo(p.Enabled),
			p.Method, p.Mode, cron, p.TZ, p.Threads, p.Retention.Daily, p.Retention.Weekly, p.Retention.Monthly, loc, yesNo(p.PITR), p.BinlogDays, by)
	}
	_ = w.Flush()
}

func orElse(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func sizeOf(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
