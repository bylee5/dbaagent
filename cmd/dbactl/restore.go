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

	var host, backup, mode, until, include, confirm string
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
time after the backup finished.`,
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
				SourceHost: b.Manifest.Hostname, SourceEnv: b.Manifest.Env, Threads: threads}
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
			} else if r.Until != nil {
				fmt.Printf("replayed %d binlog file(s) until %s\n", r.Binlogs, r.Until.Format(time.RFC3339))
			}
			if r.OldDatadir != "" {
				fmt.Printf("the old data is in %s on %s: delete it when no longer needed\n", r.OldDatadir, host)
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
	_ = run.MarkFlagRequired("host")
	_ = run.MarkFlagRequired("backup")

	c.AddCommand(run)
	return c
}
