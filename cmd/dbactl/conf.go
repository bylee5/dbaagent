package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// conf policy and manual conf backups (docs/conf-backup-redesign.md 5, 4.2).

func notifyText(n string) string {
	if n == "" {
		return "default"
	}
	return n
}

func confPolicyCmd() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "Conf backup settings per server (off until turned on)"}

	show := &cobra.Command{
		Use:   "show [<host>]",
		Short: "List every server's conf policy",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := ""
			if len(args) == 1 {
				host = args[0]
			}
			ps, err := cl().ListConfPolicies(cmd.Context(), host)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(ps)
			}
			w := table()
			fmt.Fprintln(w, "ENV\tHOST\tENABLED\tEVERY\tKEEP\tNOTIFY\tUPDATED")
			for _, p := range ps {
				upd := "-"
				if !p.Builtin {
					upd = p.UpdatedBy + " " + p.UpdatedAt.UTC().Format(time.RFC3339)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%dm\t%dd, min %d\t%s\t%s\n", p.Env, p.Hostname, yesNo(p.Enabled), p.IntervalMin,
					p.KeepDays, p.KeepMin, notifyText(p.Notify), upd)
			}
			return w.Flush()
		},
	}

	var (
		on, off           bool
		every, days, keep int
		notify, copyFrom  string
		hostsCSV          string
	)
	fields := func(cmd *cobra.Command) (api.ConfPolicy, []string, error) {
		var p api.ConfPolicy
		var fs []string
		switch {
		case on && off:
			return p, nil, errors.New("--on or --off, not both")
		case on || off:
			p.Enabled = on
			fs = append(fs, "enabled")
		}
		if cmd.Flags().Changed("every") {
			p.IntervalMin, fs = every, append(fs, "interval_min")
		}
		if cmd.Flags().Changed("keep-days") {
			p.KeepDays, fs = days, append(fs, "keep_days")
		}
		if cmd.Flags().Changed("keep-min") {
			p.KeepMin, fs = keep, append(fs, "keep_min")
		}
		if cmd.Flags().Changed("notify") {
			if notify == "default" {
				notify = ""
			}
			p.Notify, fs = notify, append(fs, "notify")
		}
		return p, fs, nil
	}
	setFlags := func(cmd *cobra.Command) {
		cmd.Flags().BoolVar(&on, "on", false, "turn conf backup on")
		cmd.Flags().BoolVar(&off, "off", false, "turn conf backup off (admin in prod)")
		cmd.Flags().IntVar(&every, "every", 5, "minutes between two comparisons (1-60)")
		cmd.Flags().IntVar(&days, "keep-days", 400, "automatic copies older than this are deleted...")
		cmd.Flags().IntVar(&keep, "keep-min", 10, "...except the newest this many of each file")
		cmd.Flags().StringVar(&notify, "notify", "default", "Slack for a change by hand: default (warning in prod, info elsewhere), off, info, warning")
	}

	set := &cobra.Command{
		Use:   "set <host> [--on|--off] [--every N] [--keep-days N] [--keep-min N] [--notify L]",
		Short: "Change one server's conf policy (only the flags given)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, fs, err := fields(cmd)
			if err != nil {
				return err
			}
			if len(fs) == 0 {
				return errors.New("nothing to change: give --on, --off, --every, --keep-days, --keep-min or --notify")
			}
			got, err := cl().ApplyConfPolicy(cmd.Context(), api.ConfPolicyApply{Hosts: args, Policy: p, Fields: fs})
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(got)
			}
			fmt.Printf("%s: conf backup %s, every %dm, keep %dd (min %d), notify %s\n", got[0].Hostname,
				map[bool]string{true: "on", false: "off"}[got[0].Enabled], got[0].IntervalMin, got[0].KeepDays, got[0].KeepMin, notifyText(got[0].Notify))
			return nil
		},
	}
	setFlags(set)

	apply := &cobra.Command{
		Use:   "apply --hosts h1,h2 [--from <host>] [--on|--off] [--every N] ...",
		Short: "Change several servers at once: the flags given, or every setting of --from",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var hosts []string
			for _, h := range strings.Split(hostsCSV, ",") {
				if h = strings.TrimSpace(h); h != "" {
					hosts = append(hosts, h)
				}
			}
			if len(hosts) == 0 {
				return errors.New("--hosts is required")
			}
			p, fs, err := fields(cmd)
			if err != nil {
				return err
			}
			if copyFrom != "" {
				if len(fs) > 0 {
					return errors.New("--from copies every setting: no other flag with it")
				}
				ps, err := cl().ListConfPolicies(cmd.Context(), copyFrom)
				if err != nil {
					return err
				}
				if len(ps) != 1 {
					return fmt.Errorf("no server %s", copyFrom)
				}
				p = ps[0]
			} else if len(fs) == 0 {
				return errors.New("nothing to change: give --from or a setting")
			}
			got, err := cl().ApplyConfPolicy(cmd.Context(), api.ConfPolicyApply{Hosts: hosts, Policy: p, Fields: fs})
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(got)
			}
			fmt.Printf("%d servers changed\n", len(got))
			return nil
		},
	}
	setFlags(apply)
	apply.Flags().StringVar(&hostsCSV, "hosts", "", "comma-separated servers")
	apply.Flags().StringVar(&copyFrom, "from", "", "copy every setting of this server")

	c.AddCommand(show, set, apply)
	return c
}

func confBackupCmd() *cobra.Command {
	c := &cobra.Command{Use: "backup", Short: "Manual conf backups: every watched file copied now, kept until deleted"}

	var note string
	run := &cobra.Command{
		Use:   "run <host> --note <why>",
		Short: "Take a manual conf backup (a conf_backup job)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, err := cl().CreateConfBackup(cmd.Context(), args[0], note)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cs)
			}
			fmt.Printf("conf backup %s of %s: job %s (dbactl job wait %s)\n", cs.ID, cs.Hostname, cs.JobID, cs.JobID)
			return nil
		},
	}
	run.Flags().StringVar(&note, "note", "", "why it is taken (required)")
	_ = run.MarkFlagRequired("note")

	var host string
	var deleted bool
	list := &cobra.Command{
		Use:   "list [--host <host>] [--deleted]",
		Short: "List manual conf backups, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			sets, err := cl().ListConfBackups(cmd.Context(), host, deleted)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(sets)
			}
			w := table()
			fmt.Fprintln(w, "ID\tHOST\tCREATED\tBY\tFILES\tSTATE\tNOTE")
			for _, cs := range sets {
				state := "kept"
				if cs.DeletedAt != nil {
					state = "deleted by " + cs.DeletedBy
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", cs.ID, cs.Hostname, cs.CreatedAt.UTC().Format(time.RFC3339),
					cs.CreatedBy, len(cs.Copies), state, cs.Note)
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&host, "host", "", "one server")
	list.Flags().BoolVar(&deleted, "deleted", false, "deleted ones too")

	show := &cobra.Command{
		Use:   "show <id>",
		Short: "Show a manual conf backup and its copies (dbactl conf show --host H --engine E <time> prints one)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, err := cl().GetConfBackup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cs)
			}
			fmt.Printf("%s of %s by %s at %s: %s\n", cs.ID, cs.Hostname, cs.CreatedBy, cs.CreatedAt.UTC().Format(time.RFC3339), cs.Note)
			w := table()
			fmt.Fprintln(w, "ENGINE\tPATH\tTIME\tSHA256")
			for _, cp := range cs.Copies {
				sha := cp.SHA256
				if len(sha) > 8 {
					sha = sha[:8]
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", cp.Engine, cp.Path, cp.DetectedAt.UTC().Format("20060102T150405Z"), sha)
			}
			return w.Flush()
		},
	}

	del := &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a manual conf backup and its copies (operator; admin in prod)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, err := cl().DeleteConfBackup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cs)
			}
			fmt.Printf("conf backup %s of %s deleted\n", cs.ID, cs.Hostname)
			return nil
		},
	}

	c.AddCommand(run, list, show, del)
	return c
}
