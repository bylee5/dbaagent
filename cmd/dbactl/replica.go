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

func replicaCmd() *cobra.Command {
	c := &cobra.Command{Use: "replica", Short: "Set up replication (docs/ha.md 6)"}
	var req api.ReplicaRequest
	var planOnly, wait bool
	setup := &cobra.Command{
		Use:   "setup --source <host> --replica <host> [--backup <id>] [--confirm <replica>]",
		Short: "Make --replica a MySQL replica of --source, or a member of its MongoDB replica set",
		Long: `Makes --replica a MySQL replica of --source with three jobs, each waiting for the one before:

  1. repl_account   on the source: the replication account dba_repl (REQUIRE SSL). Its password
                    is the source's vault secret mysql.dba_repl, made on first use; each job gets
                    it sealed to that agent's job key.
  2. restore        on the replica: the source's backup, new-host (the replica must be freshly
                    installed: the agent refuses a server with application schemas).
  3. replica_start  on the replica: server_id from its host name, read_only and super_read_only
                    (also in my.cnf), a new server_uuid if the restore copied the source's,
                    CHANGE REPLICATION SOURCE with GTID auto-position and SSL, START REPLICA, and a
                    wait until both threads run.

Both servers are in the same env and run the same MySQL major with GTIDs and the binary log.
--backup defaults to the source's newest physical backup or consistent dump; the source must
still have the binary logs written since that backup. --plan prints the checks only.
In prod it needs admin and --confirm <replica>.

--engine mongodb adds --replica to the replica set of --source (the primary), with two jobs:

  1. rs_join        on the new member: escrows the set's keyFile and the agent's account
                    passwords (from the primary's vault, sealed to its job key), moves the data
                    directory aside, starts mongod empty. It refuses a server with application
                    databases.
  2. rs_member_add  on the primary: adds it with priority 0 and votes 0, waits for the initial
                    sync (up to 24h), then gives votes while the voting members stay odd.

--engine postgresql makes --replica a streaming standby of --source (docs/ha.md 6.4), with two
jobs:

  1. repl_account   on the source: the role dba_repl (REPLICATION, password from the vault secret
                    postgresql.dba_repl, kept on both servers), a pg_hba.conf line for the
                    replica's address, the physical slot dba_<replica> and
                    max_slot_wal_keep_size = 20GB when unset. When listen_addresses is localhost
                    only, it is set to '*' and the source is restarted, only with --restart.
  2. replica_start  on the replica: moves the data directory aside, pg_basebackup from the slot,
                    primary_conninfo and standby.signal, starts and waits for streaming. The
                    standby takes the source's dba_agent and dba_exporter passwords. It refuses
                    a server with application databases.

Both servers are in the same env and run the same PostgreSQL major. No backup is used.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pl, err := cl().Replica(ctx, req, true)
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(pl)
			}
			if planOnly || !pl.OK {
				printReplicaPlan(pl)
				if !pl.OK {
					return errors.New("the replica setup would fail: fix the errors above")
				}
				return nil
			}
			pl, err = cl().Replica(ctx, req, false)
			if err != nil {
				return err
			}
			if asJSON && !wait {
				return printJSON(pl)
			}
			for _, j := range pl.Jobs {
				fmt.Printf("%s %-13s %s\n", j.ID, j.Type, j.Hostname)
			}
			if !wait {
				return nil
			}
			for _, j := range pl.Jobs {
				d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
				if err != nil {
					return err
				}
				if d.Job.State != api.JobSucceeded {
					return fmt.Errorf("job %s (%s) ended %s: %s", d.Job.ID, d.Job.Type, d.Job.State, d.Job.Message)
				}
				fmt.Printf("%s %s: %s\n", d.Job.ID, d.Job.Type, d.Job.State)
			}
			if req.Engine == api.EngineMongoDB {
				fmt.Printf("%s is a member of %s's replica set\n", req.Replica, req.Source)
			} else if req.Engine == api.EnginePostgreSQL {
				fmt.Printf("%s is a standby of %s\n", req.Replica, req.Source)
			} else {
				fmt.Printf("%s replicates from %s\n", req.Replica, req.Source)
			}
			return nil
		},
	}
	f := setup.Flags()
	f.StringVar(&req.Engine, "engine", api.EngineMySQL, "mysql, mongodb to add a member to the source's replica set, or postgresql for a standby")
	f.StringVar(&req.Source, "source", "", "the source server (MongoDB: the primary)")
	f.StringVar(&req.Replica, "replica", "", "the server that becomes its replica (its data is replaced)")
	f.StringVar(&req.BackupID, "backup", "", "the source's backup to start from (default: the newest that fits)")
	f.BoolVar(&req.Restart, "restart", false, "PostgreSQL: restart the source when listen_addresses must change")
	f.StringVar(&req.Confirm, "confirm", "", "the replica's hostname, required in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the three jobs")
	_ = setup.MarkFlagRequired("source")
	_ = setup.MarkFlagRequired("replica")
	c.AddCommand(setup, switchoverCmd(), replicaRemoveCmd(), rollingUpgradeCmd(), failoverBackfillCmd())
	return c
}

func switchoverCmd() *cobra.Command {
	var req api.SwitchoverRequest
	var planOnly, wait bool
	c := &cobra.Command{
		Use:   "switchover [--engine mongodb|postgresql] --primary <host> --replica <host> [--confirm <primary>]",
		Short: "Make the replica the source and the source its replica",
		Long: `MySQL: a planned switchover with three jobs, each waiting for the one before (docs/ha.md 7.1):

  1. switchover_demote   on the source: super_read_only, then waits up to 60s for the replica
                         to apply its transactions; when it does not, the source writes again.
  2. switchover_promote  on the replica: checks the source is read only, applies its GTIDs,
                         leaves replication and takes writes.
  3. replica_start       on the old source: replicates from the new source.

When the promote fails before it leaves replication, the controller creates switchover_revert
on the old source, which writes again only while the replica is still read only. Writes stop
during the switchover; moving the applications (DNS, proxy) is up to you. The source must have
this one replica, running with at most 60s of lag. In prod it needs admin and --confirm <primary>.

MongoDB (--engine mongodb, docs/ha.md 7.2): one job, rs_stepdown on the PRIMARY. It raises the
priority of --replica (a voting SECONDARY with at most 60s of lag) above every other member's,
steps down and waits up to 2 minutes for --replica to be the PRIMARY. Drivers using the replica
set connection string follow by themselves.

PostgreSQL (--engine postgresql, docs/ha.md 7.7): three jobs, as for MySQL.

  1. switchover_demote   on the primary: with less than 16MB of lag, CHECKPOINT and a clean
                         stop, then waits up to 60s for the standby to have received the last
                         checkpoint; when it does not, the primary starts again.
  2. switchover_promote  on the standby: replays what it received, pg_promote(), adds the
                         pg_hba.conf line and slot for the old primary.
  3. replica_start       on the old primary: standby.signal and primary_conninfo to the new
                         primary, starts and waits for streaming. When it fails it stays stopped.

When the promote fails before promoting, switchover_revert starts the old primary again. The
primary must have this one standby (made by dbactl replica setup), streaming with at most 60s
of lag.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pl, err := cl().Switchover(ctx, req, true)
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(pl)
			}
			if planOnly || !pl.OK {
				printReplicaPlan(pl)
				if !pl.OK {
					return errors.New("the switchover would fail: fix the errors above")
				}
				return nil
			}
			if pl, err = cl().Switchover(ctx, req, false); err != nil {
				return err
			}
			for _, j := range pl.Jobs {
				fmt.Printf("%s %-18s %s\n", j.ID, j.Type, j.Hostname)
			}
			if !wait {
				return nil
			}
			for _, j := range pl.Jobs {
				d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
				if err != nil {
					return err
				}
				if d.Job.State != api.JobSucceeded {
					return fmt.Errorf("job %s (%s) ended %s: %s", d.Job.ID, d.Job.Type, d.Job.State, d.Job.Message)
				}
				fmt.Printf("%s %s: %s\n", d.Job.ID, d.Job.Type, d.Job.State)
			}
			if req.Engine == api.EngineMongoDB {
				fmt.Printf("%s is the PRIMARY\n", req.Replica)
				return nil
			}
			fmt.Printf("%s is the source, %s replicates from it\n", req.Replica, req.Primary)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&req.Engine, "engine", api.EngineMySQL, "mysql, mongodb or postgresql")
	f.StringVar(&req.Primary, "primary", "", "the source (PRIMARY) now")
	f.StringVar(&req.Replica, "replica", "", "its replica (a SECONDARY), the new source")
	f.StringVar(&req.Confirm, "confirm", "", "the source's hostname, required in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the jobs")
	_ = c.MarkFlagRequired("primary")
	_ = c.MarkFlagRequired("replica")
	return c
}

func failoverBackfillCmd() *cobra.Command {
	req := api.FailoverBackfillRequest{Engine: api.EngineMySQL}
	var include, exclude string
	var planOnly, wait bool
	c := &cobra.Command{
		Use:   "backfill --old <host> --new <host> [--include ...] [--execute [--confirm <new>]]",
		Short: "After a promotion by hand: find, check and replay the old source's lost transactions",
		Long: `MySQL, after a replica was promoted by hand because its source failed (docs/ha.md 7.8).
The old source, started again read-only (super_read_only=ON), may hold transactions the new
source never received. One job, failover_backfill on the new source:

  1. compares the two gtid_executed: the GTIDs only the old source has
  2. reads their binlogs from the old source as the replication account
  3. pt-binlog-backfill conflicts: rows on the new source that differ from what those changes
     expect (changed since, missing, or a key already taken)
  4. with --execute and no conflict: replays the row changes as plain statements (new GTIDs on
     the new source) and verifies them. With any conflict nothing is applied.

Run it first without --execute and read the report. DDL and statement-format changes are not
replayed. Afterwards the old source has GTIDs the new one lacks: make it a replica again with
dbactl replica setup (a restore). The new source needs pt-binlog-backfill (tool_install).
With --execute in prod it needs admin and --confirm <new>.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			req.Include, req.Exclude = splitList(include), splitList(exclude)
			pl, err := cl().FailoverBackfill(ctx, req, true)
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(pl)
			}
			if planOnly || !pl.OK {
				printReplicaPlan(pl)
				if !pl.OK {
					return errors.New("the job would fail: fix the errors above")
				}
				return nil
			}
			if pl, err = cl().FailoverBackfill(ctx, req, false); err != nil {
				return err
			}
			j := pl.Jobs[0]
			fmt.Printf("%s %s %s\n", j.ID, j.Type, j.Hostname)
			if !wait {
				return nil
			}
			d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
			if err != nil {
				return err
			}
			var r api.FailoverBackfillResult
			_ = json.Unmarshal(d.Job.Result, &r)
			if asJSON {
				return printJSON(r)
			}
			switch {
			case d.Job.State != api.JobSucceeded && r.Missing == "":
				// a failed job keeps no result: the message says it all
			case r.Missing == "":
				fmt.Printf("%s has no transaction %s lacks\n", req.OldPrimary, req.NewPrimary)
			default:
				fmt.Printf("only on %s: %s\n", req.OldPrimary, r.Missing)
				fmt.Printf("binlog files read: %d, row changes: %d\n", r.Files, r.Statements)
				if r.Report != "" {
					fmt.Printf("conflicts check:\n%s\n", r.Report)
				}
				if r.Applied {
					fmt.Printf("applied on %s; verify: %s\n", req.NewPrimary, r.Verify)
				} else if d.Job.State == api.JobSucceeded && r.Statements > 0 {
					fmt.Println("nothing applied: run again with --execute to replay them")
				}
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&req.OldPrimary, "old", "", "the failed source, running again read-only")
	f.StringVar(&req.NewPrimary, "new", "", "the promoted replica, the source now")
	f.StringVar(&include, "include", "", "only these: comma-separated schema or schema.table")
	f.StringVar(&exclude, "exclude", "", "not these: comma-separated schema or schema.table")
	f.BoolVar(&req.Execute, "execute", false, "replay the changes when nothing conflicts (default: find and check only)")
	f.StringVar(&req.Confirm, "confirm", "", "the new source's hostname, required with --execute in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the job and print what it found")
	_ = c.MarkFlagRequired("old")
	_ = c.MarkFlagRequired("new")
	return c
}

// splitList splits a comma-separated list, dropping empty items.
func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func replicaRemoveCmd() *cobra.Command {
	req := api.ReplicaRemoveRequest{Engine: api.EngineMongoDB}
	var planOnly, wait bool
	c := &cobra.Command{
		Use:   "remove --primary <host> --member <host:port> [--confirm <primary>]",
		Short: "Remove a member from a MongoDB replica set",
		Long: `One job, rs_member_remove on the PRIMARY (docs/ha.md 7.3). It refuses the PRIMARY itself
(switch over first) and a removal that would leave fewer than a majority of the voting members
up. When the voting members become even, a joining member that finished its sync gets a vote.
The removed mongod keeps running in REMOVED state; unregister its agent if the server goes.
In prod it needs admin and --confirm <primary>.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pl, err := cl().ReplicaRemove(ctx, req, true)
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(pl)
			}
			if planOnly || !pl.OK {
				printReplicaPlan(pl)
				if !pl.OK {
					return errors.New("the removal would fail: fix the errors above")
				}
				return nil
			}
			if pl, err = cl().ReplicaRemove(ctx, req, false); err != nil {
				return err
			}
			for _, j := range pl.Jobs {
				fmt.Printf("%s %-18s %s\n", j.ID, j.Type, j.Hostname)
				if !wait {
					continue
				}
				d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
				if err != nil {
					return err
				}
				if d.Job.State != api.JobSucceeded {
					return fmt.Errorf("job %s (%s) ended %s: %s", d.Job.ID, d.Job.Type, d.Job.State, d.Job.Message)
				}
				fmt.Printf("%s %s: %s\n", d.Job.ID, d.Job.Type, d.Job.State)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&req.Primary, "primary", "", "the PRIMARY's hostname")
	f.StringVar(&req.Member, "member", "", "host:port of the member to remove")
	f.StringVar(&req.Confirm, "confirm", "", "the PRIMARY's hostname, required in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the job")
	_ = c.MarkFlagRequired("primary")
	_ = c.MarkFlagRequired("member")
	return c
}

func printReplicaPlan(p api.ReplicaPlan) {
	for _, c := range p.Checks {
		mark := map[string]string{"ok": "ok   ", "warn": "WARN ", "error": "ERROR"}[c.Level]
		fmt.Printf("%s %-8s %s\n", mark, c.Name, c.Message)
	}
	if p.Backup != nil {
		fmt.Printf("starts from backup %s; ", p.Backup.ID)
	}
	if p.Role != "" {
		fmt.Printf("needs %s%s\n", p.Role, map[bool]string{true: " and --confirm"}[p.Confirm])
	}
}

func rollingUpgradeCmd() *cobra.Command {
	req := api.RollingUpgradeRequest{Engine: api.EngineMySQL}
	var planOnly, wait bool
	c := &cobra.Command{
		Use:   "upgrade [--engine mongodb] --primary <host> --replica <host> --repo <repo> [--version <v>] [--confirm <primary>]",
		Short: "Move a MySQL source and its replica, or a MongoDB replica set, to the next major",
		Long: `MySQL: five jobs, each waiting for the one before (docs/ha.md 7.5):

  1. major_upgrade       on the replica
  2. switchover_demote   on the source (stops writing, waits for the replica)
  3. switchover_promote  on the replica (now the source, on the new major)
  4. major_upgrade       on the old source (read only, not replicating)
  5. replica_start       on the old source (replicates from the new source)

The old source replicates again only once it runs the new major. When a job fails the ones
after it are canceled; a failed promote makes switchover_revert as in a switchover. The jobs
start now, whatever the change windows. Move the applications to --replica once step 3 is
done. In prod it needs admin and --confirm <primary>.

MongoDB (--engine mongodb, docs/ha.md 7.6): major_upgrade on --replica, then on every other
SECONDARY of the set, then rs_stepdown makes --replica the PRIMARY, then major_upgrade on the
old PRIMARY (a SECONDARY by then). Every member must be managed by an agent. The
featureCompatibilityVersion stays: raise it with mongodb_fcv when all runs well.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pl, err := cl().RollingUpgrade(ctx, req, true)
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(pl)
			}
			if planOnly || !pl.OK {
				printReplicaPlan(pl)
				if !pl.OK {
					return errors.New("the rolling upgrade would fail: fix the errors above")
				}
				return nil
			}
			if pl, err = cl().RollingUpgrade(ctx, req, false); err != nil {
				return err
			}
			for _, j := range pl.Jobs {
				fmt.Printf("%s %-18s %s\n", j.ID, j.Type, j.Hostname)
			}
			if !wait {
				return nil
			}
			for _, j := range pl.Jobs {
				d, err := cl().WaitJob(ctx, j.ID, 5*time.Second)
				if err != nil {
					return err
				}
				if d.Job.State != api.JobSucceeded {
					return fmt.Errorf("job %s (%s on %s) ended %s: %s", d.Job.ID, d.Job.Type, d.Job.Hostname, d.Job.State, d.Job.Message)
				}
				fmt.Printf("%s %s %s: %s\n", d.Job.ID, d.Job.Type, d.Job.Hostname, d.Job.State)
			}
			if req.Engine == api.EngineMongoDB {
				fmt.Printf("%s is the PRIMARY; all members run %s (featureCompatibilityVersion unchanged: mongodb_fcv)\n", req.Replica, req.Repo)
				return nil
			}
			fmt.Printf("%s is the source on %s, %s replicates from it\n", req.Replica, req.Repo, req.Primary)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&req.Engine, "engine", api.EngineMySQL, "mysql or mongodb")
	f.StringVar(&req.Primary, "primary", "", "the source (PRIMARY) now, upgraded last")
	f.StringVar(&req.Replica, "replica", "", "its replica, upgraded first and the new source (PRIMARY)")
	f.StringVar(&req.Repo, "repo", "", "the target repository (mysql97, mysql2610, mongodb90)")
	f.StringVar(&req.Version, "version", "", "a version in --repo (default: the latest)")
	f.StringVar(&req.Confirm, "confirm", "", "the source's hostname, required in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the jobs")
	_ = c.MarkFlagRequired("primary")
	_ = c.MarkFlagRequired("replica")
	_ = c.MarkFlagRequired("repo")
	return c
}
