package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

func restoreCmd() *cobra.Command {
	c := &cobra.Command{Use: "restore", Short: "Restore a full backup, optionally to a point in time (DESIGN 7.5)"}

	var host, backup, mode, until, include, confirm, location, storage, maskSet string
	var planOnly, noMask bool
	var threads int
	var wait bool
	run := &cobra.Command{
		Use:   "run --host <target> --backup <backup-id> --mode new-host|in-place|partial",
		Short: "Create a restore job",
		Long: `Restores <backup-id> onto --host.

  new-host  the target is a freshly installed server without application schemas
  in-place  replaces the target's data; the old data directory is renamed aside, not deleted
            (needs --confirm <host>; admin in prod)
  partial   loads --include schemas or schema.table into the running server
            (MongoDB: databases or db.collection, which replace the existing ones)

--until replays the source's shipped binary logs (MongoDB: oplog) up to that time (RFC 3339,
e.g. 2026-12-08T14:05:00+09:00). Events at or after it are not applied. MongoDB needs a
time after the backup finished. MySQL partial + --until is a table point-in-time restore: the
--include tables are loaded as of the backup, then only their row changes are replayed from the
binlogs with pt-binlog-backfill (tool_install) and verified; other tables are not touched.

The controller checks the restore first (copy, chain, target, tool, PITR coverage) and refuses
to create it when a check fails; --plan prints the checks without creating the job. A physical
backup (XtraBackup) restores its whole chain and cannot be restored partially.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			b, err := cl().GetBackup(ctx, backup)
			if err != nil {
				return err
			}
			if b.Status != api.BackupOK {
				return fmt.Errorf("backup %s is %s", b.ID, b.Status)
			}
			p := api.RestoreParams{Engine: b.Manifest.Engine, Mode: mode, BackupID: b.ID,
				SourceHost: b.Manifest.Hostname, SourceEnv: b.Manifest.Env, Threads: threads, Location: location, Storage: storage,
				MaskSet: maskSet, NoMask: noMask}
			if until != "" {
				t, err := time.Parse(time.RFC3339, until)
				if err != nil {
					return fmt.Errorf("--until: %w", err)
				}
				t = t.UTC()
				p.Until = &t
			}
			if include != "" {
				p.Include = strings.Split(include, ",")
			}
			if mode == "" {
				return errors.New("--mode is required")
			}
			plan, err := cl().RestorePlan(ctx, api.RestorePlanRequest{Hostname: host, Restore: p})
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(plan)
			}
			if planOnly || !plan.OK {
				printRestorePlan(plan)
				if !plan.OK {
					return errors.New("the restore would fail: fix the errors above")
				}
				return nil
			}
			if plan.Params != nil {
				p = *plan.Params
			}
			params, _ := json.Marshal(p)
			j, err := cl().CreateJob(ctx, api.CreateJobRequest{Hostname: host, Type: "restore", Params: params, Confirm: confirm})
			if err != nil {
				return err
			}
			if !wait {
				fmt.Println(j.ID)
				return nil
			}
			d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
			if err != nil {
				return err
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			var r api.RestoreResult
			_ = json.Unmarshal(d.Job.Result, &r)
			if asJSON {
				return printJSON(r)
			}
			fmt.Printf("restored %s (%s) onto %s: %d application schema(s)\n", r.BackupID, r.Mode, host, r.Schemas)
			if r.Until != nil && r.Engine == api.EngineMongoDB {
				fmt.Printf("replayed %d oplog chunk(s) until %s\n", r.Oplogs, r.Until.Format(time.RFC3339))
			} else if r.Until != nil && r.Engine == api.EnginePostgreSQL {
				fmt.Printf("replayed %d WAL file(s) until %s\n", r.Binlogs, r.Until.Format(time.RFC3339))
			} else if r.Until != nil {
				fmt.Printf("replayed %d binlog file(s) until %s\n", r.Binlogs, r.Until.Format(time.RFC3339))
			}
			if r.Backfill != nil {
				fmt.Printf("tables %s: %d row change(s) applied; verify: %s\n", r.Backfill.Tables, r.Backfill.Statements, r.Backfill.Verify)
			}
			if r.OldDatadir != "" {
				fmt.Printf("the old data is in %s on %s: delete it when no longer needed\n", r.OldDatadir, host)
			}
			if r.Masked != nil {
				for _, c := range r.Masked.Columns {
					if c.Skipped != "" {
						fmt.Printf("mask %s: skipped (%s)\n", c.Rule, c.Skipped)
					} else {
						fmt.Printf("mask %s: %d row(s)\n", c.Rule, c.Rows)
					}
				}
			}
			return nil
		},
	}
	f := run.Flags()
	f.StringVar(&host, "host", "", "target host")
	f.StringVar(&backup, "backup", "", "backup id (dbactl backup list)")
	f.StringVar(&mode, "mode", "", "new-host, in-place or partial")
	f.StringVar(&until, "until", "", "PITR target time (RFC 3339)")
	f.StringVar(&include, "include", "", "partial: comma-separated schemas or schema.table")
	f.IntVar(&threads, "threads", 0, "load threads (default 4)")
	f.StringVar(&confirm, "confirm", "", "the target hostname, required for in-place")
	f.BoolVar(&wait, "wait", false, "wait for the job and print the result")
	f.StringVar(&location, "location", "", "read this copy: s3 or local (default: S3 if there is one)")
	f.StringVar(&storage, "storage", "", "with --location s3: the named storage of the copy")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.StringVar(&maskSet, "mask-set", "", "mask the restored data with this mask set (dbactl mask list); a prod backup on a stg or dev server needs it or --no-mask")
	f.BoolVar(&noMask, "no-mask", false, "restore a prod backup on a stg or dev server without masking (recorded in the audit log)")
	_ = run.MarkFlagRequired("host")
	_ = run.MarkFlagRequired("backup")

	c.AddCommand(run, restoreTestCmd())
	return c
}

func restoreTestCmd() *cobra.Command {
	var host, source, sourceEnv, engine, backup, until string
	var threads int
	var wait bool
	c := &cobra.Command{
		Use:   "test --host <test server> --source <host> [--source-env <env>] --engine mysql|mongodb",
		Short: "Restore a backup onto a test server, check it and measure the RTO (restore_test)",
		Long: `Restores the newest consistent backup of --source (or --backup) onto --host, runs the
restore's checks and compares the time with the RTO target (DESIGN 8.1). On success the backup
is marked verified (dbactl backup list, VERIFIED) and the agent of --host exports
dba_restore_duration_seconds.

The test server may be in another env than the source (--source-env, DESIGN 3.4): it reads
the backup through the controller for the duration of the job. prod data onto a non-prod test
server needs admin; non-prod data never goes into prod.

The first restore_test on a host needs a server without application data; later runs replace
what the previous restore_test loaded, without --confirm. Use a dedicated test server.

Weekly: dbactl schedule create ... --type restore_test --params '{"engine":"mysql","source_host":"<host>","source_env":"<env>"}'`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			p := api.RestoreTestParams{Engine: engine, SourceHost: source, SourceEnv: api.Env(sourceEnv), BackupID: backup, Threads: threads}
			if backup != "" {
				b, err := cl().GetBackup(ctx, backup)
				if err != nil {
					return err
				}
				p.SourceHost, p.SourceEnv, p.Engine = b.Manifest.Hostname, b.Manifest.Env, b.Manifest.Engine
			}
			if until != "" {
				t, err := time.Parse(time.RFC3339, until)
				if err != nil {
					return fmt.Errorf("--until: %w", err)
				}
				t = t.UTC()
				p.Until = &t
			}
			if p.SourceHost == "" || p.Engine == "" {
				return errors.New("--source and --engine (or --backup) are required")
			}
			params, _ := json.Marshal(p)
			j, err := cl().CreateJob(ctx, api.CreateJobRequest{Hostname: host, Type: "restore_test", Params: params})
			if err != nil {
				return err
			}
			if !wait {
				fmt.Println(j.ID)
				return nil
			}
			d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
			if err != nil {
				return err
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			var r api.RestoreTestResult
			_ = json.Unmarshal(d.Job.Result, &r)
			if asJSON {
				return printJSON(r)
			}
			took := time.Duration(r.Seconds * float64(time.Second)).Round(time.Second)
			target := time.Duration(r.RTOTarget * float64(time.Second))
			fmt.Printf("restored %s of %s onto %s in %s: %s, %.1f GB/h, %d application schema(s)\n",
				r.BackupID, r.Source, host, took, sizeOf(r.DataBytes), r.GBPerHour, r.Schemas)
			verdict := "within"
			if r.RTOExceeded {
				verdict = "OVER"
			}
			fmt.Printf("RTO target %s: %s\n", target, verdict)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&host, "host", "", "test server (target)")
	f.StringVar(&source, "source", "", "host whose newest backup is restored")
	f.StringVar(&sourceEnv, "source-env", "", "env of --source (default: the test server's)")
	f.StringVar(&engine, "engine", "", "mysql, mongodb, mssql or postgresql")
	f.StringVar(&backup, "backup", "", "a specific backup id instead of the newest")
	f.StringVar(&until, "until", "", "also replay the shipped logs up to this time (RFC 3339)")
	f.IntVar(&threads, "threads", 0, "load threads (default 4)")
	f.BoolVar(&wait, "wait", false, "wait for the job and print the result")
	_ = c.MarkFlagRequired("host")
	return c
}
