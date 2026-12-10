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
	c := &cobra.Command{Use: "backup", Short: "Full backups in S3 (DESIGN 7.4, 8)"}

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
			fmt.Fprintln(w, "ID\tHOST\tENV\tENGINE\tSTATUS\tSTARTED\tTOOK\tSTORED\tPITR FROM\tVERIFIED")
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
				st := b.Status
				if b.JobID == "" {
					st += " (schedule)"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", b.ID, m.Hostname, m.Env, m.Engine, st,
					ts(&m.StartedAt), took, sizeOf(m.StoredBytes), pitr, ts(b.VerifiedAt))
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&q.Host, "host", "", "only this host")
	list.Flags().StringVar(&q.Env, "env", "", "only this env")
	list.Flags().StringVar(&q.Status, "status", "", "ok, failed or deleted")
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

	var host, runEngine string
	var threads int
	var inconsistent, wait bool
	run := &cobra.Command{
		Use:   "run --host <host>",
		Short: "Take a full backup now (a backup job)",
		Long: `Creates a backup job: the same dump the host's backup schedule takes. Use it before
risky changes; update jobs do not take one themselves.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, _ := json.Marshal(api.BackupParams{Engine: runEngine, Threads: threads, Inconsistent: inconsistent})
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
			fmt.Printf("backup %s: s3://%s/%s (%s)\n", m.BackupID, m.Bucket, m.Prefix, sizeOf(m.StoredBytes))
			return nil
		},
	}
	run.Flags().StringVar(&host, "host", "", "host to back up")
	run.Flags().StringVar(&runEngine, "engine", api.EngineMySQL, "mysql or mongodb")
	run.Flags().IntVar(&threads, "threads", 0, "dump threads (default 4)")
	run.Flags().BoolVar(&inconsistent, "inconsistent", false, "no global read lock (not in prod; no PITR)")
	run.Flags().BoolVar(&wait, "wait", false, "wait for the job and print the backup")
	_ = run.MarkFlagRequired("host")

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

	c.AddCommand(list, get, run, policyCmd(), retention)
	return c
}

func policyCmd() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "Recurring backup policies (the agents run them, D5)"}

	var env string
	list := &cobra.Command{
		Use:   "list [--env <env>]",
		Short: "List stored policies (hosts without one use their env's, then the default)",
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
		Short: "Show the policy a host runs",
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
	show.Flags().StringVar(&showEngine, "engine", api.EngineMySQL, "mysql or mongodb")

	var p api.BackupPolicy
	var pEnv string
	var disabled bool
	set := &cobra.Command{
		Use:   "set --env <env> [--host <host>] [flags]",
		Short: "Set the policy of an env, or override it for one host",
		Long: `Sets every field: flags left out take the default (daily 03:00 Asia/Seoul, 4 threads,
keep 7 daily / 4 weekly / 12 monthly, binlogs 7 days). --host overrides the env's policy for
that host only.`,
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
	sf.StringVar(&pEnv, "env", "", "env of the policy")
	sf.StringVar(&p.Hostname, "host", "", "override for this host only")
	sf.StringVar(&p.Engine, "engine", d.Engine, "mysql or mongodb")
	sf.StringVar(&p.Cron, "cron", d.Cron, "when, in --tz (5 or 6 fields, or @daily)")
	sf.StringVar(&p.TZ, "tz", d.TZ, "time zone of --cron")
	sf.IntVar(&p.Threads, "threads", d.Threads, "dump threads")
	sf.IntVar(&p.Retention.Daily, "keep-daily", d.Retention.Daily, "daily backups to keep")
	sf.IntVar(&p.Retention.Weekly, "keep-weekly", d.Retention.Weekly, "weekly backups to keep")
	sf.IntVar(&p.Retention.Monthly, "keep-monthly", d.Retention.Monthly, "monthly backups to keep")
	sf.IntVar(&p.BinlogDays, "binlog-days", d.BinlogDays, "days of binlogs to keep for PITR")
	sf.BoolVar(&disabled, "disabled", false, "no recurring backups (retention still applies)")
	_ = set.MarkFlagRequired("env")

	var uEnv, uHost, uEngine string
	unset := &cobra.Command{
		Use:   "unset --env <env> [--host <host>]",
		Short: "Remove a policy (a host falls back to its env's policy, an env to the default)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cl().DeleteBackupPolicy(cmd.Context(), uEnv, uHost, uEngine)
		},
	}
	unset.Flags().StringVar(&uEnv, "env", "", "env of the policy")
	unset.Flags().StringVar(&uHost, "host", "", "the host override to remove")
	unset.Flags().StringVar(&uEngine, "engine", api.EngineMySQL, "mysql or mongodb")
	_ = unset.MarkFlagRequired("env")

	c.AddCommand(list, show, set, unset)
	return c
}

func printPolicies(ps []api.BackupPolicy) {
	w := table()
	fmt.Fprintln(w, "ENV\tHOST\tENGINE\tENABLED\tCRON\tTZ\tTHREADS\tKEEP D/W/M\tBINLOG DAYS\tBY")
	for _, p := range ps {
		host, by := p.Hostname, p.UpdatedBy
		if host == "" {
			host = "*"
		}
		if by == "" {
			by = "(default)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d/%d/%d\t%d\t%s\n", p.Env, host, p.Engine, yesNo(p.Enabled), p.Cron, p.TZ,
			p.Threads, p.Retention.Daily, p.Retention.Weekly, p.Retention.Monthly, p.BinlogDays, by)
	}
	_ = w.Flush()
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
