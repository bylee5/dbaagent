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

	var host string
	var threads int
	var inconsistent, wait bool
	run := &cobra.Command{
		Use:   "run --host <host>",
		Short: "Take a full backup now (a backup job)",
		Long: `Creates a backup job: the same dump the host's backup schedule takes. Use it before
risky changes; update jobs do not take one themselves.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, _ := json.Marshal(api.BackupParams{Engine: api.EngineMySQL, Threads: threads, Inconsistent: inconsistent})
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
	run.Flags().IntVar(&threads, "threads", 0, "dump threads (default 4)")
	run.Flags().BoolVar(&inconsistent, "inconsistent", false, "no global read lock (not in prod; no PITR)")
	run.Flags().BoolVar(&wait, "wait", false, "wait for the job and print the backup")
	_ = run.MarkFlagRequired("host")

	c.AddCommand(list, get, run)
	return c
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
