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

// conf policy and manual conf backups (docs/conf-backup-redesign.md 5, 4.2).

func notifyText(n string) string {
	if n == "" {
		return "default"
	}
	return n
}

func confPolicyCmd() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "File backup settings per server (off until turned on)"}

	show := &cobra.Command{
		Use:   "show [<host>]",
		Short: "List every server's file backup policy",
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
			fmt.Fprintln(w, "ENV\tHOST\tENABLED\tFILES\tEVERY\tKEEP\tWHERE\tNOTIFY\tUPDATED")
			for _, p := range ps {
				upd := "-"
				if !p.Builtin {
					upd = p.UpdatedBy + " " + p.UpdatedAt.UTC().Format(time.RFC3339)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%dm\t%dd, min %d\t%s\t%s\t%s\n", p.Env, p.Hostname, yesNo(p.Enabled), targetsText(p), p.IntervalMin,
					p.KeepDays, p.KeepMin, whereText(p), notifyText(p.Notify), upd)
			}
			return w.Flush()
		},
	}

	var (
		on, off           bool
		every, days, keep int
		notify, copyFrom  string
		hostsCSV          string
		skip, paths, keys []string
		withPaths         bool
		location, storage string
		localPath         string
		localKeep         int
		localMaxMB        int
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
		if cmd.Flags().Changed("skip") {
			p.Off, fs = nonEmpty(skip), append(fs, "off")
		}
		if cmd.Flags().Changed("extra-path") {
			p.ExtraPaths, fs = nonEmpty(paths), append(fs, "extra_paths")
		}
		if cmd.Flags().Changed("extra-key") {
			p.ExtraKeys, fs = nonEmpty(keys), append(fs, "extra_keys")
		}
		if cmd.Flags().Changed("location") {
			p.Location, fs = location, append(fs, "location")
		}
		if cmd.Flags().Changed("storage") {
			p.Storage, fs = storage, append(fs, "storage")
		}
		if cmd.Flags().Changed("local-path") {
			p.LocalPath, fs = localPath, append(fs, "local_path")
		}
		if cmd.Flags().Changed("local-keep") {
			p.LocalKeep, fs = localKeep, append(fs, "local_keep")
		}
		if cmd.Flags().Changed("local-max-mb") {
			p.LocalMaxMB, fs = localMaxMB, append(fs, "local_max_mb")
		}
		return p, fs, nil
	}
	setFlags := func(cmd *cobra.Command) {
		cmd.Flags().BoolVar(&on, "on", false, "turn file backup on")
		cmd.Flags().BoolVar(&off, "off", false, "turn file backup off (admin in prod)")
		cmd.Flags().IntVar(&every, "every", 5, "minutes between two comparisons (1-60)")
		cmd.Flags().IntVar(&days, "keep-days", 400, "automatic copies older than this are deleted...")
		cmd.Flags().IntVar(&keep, "keep-min", 10, "...except the newest this many of each file")
		cmd.Flags().StringVar(&notify, "notify", "default", "Slack for a change by hand: default (warning in prod, info elsewhere), off, info, warning")
		cmd.Flags().StringSliceVar(&skip, "skip", nil, `packages whose files are not watched (replaces the list; --skip "" clears it; admin in prod to add)`)
		cmd.Flags().StringSliceVar(&paths, "extra-path", nil, `more files or globs under /etc/ (replaces the list; text files are not masked)`)
		cmd.Flags().StringSliceVar(&keys, "extra-key", nil, "more key fragments whose values are masked (replaces the list)")
		cmd.Flags().StringVar(&location, "location", "s3", "where the copies go: s3, local (no bucket needed; lost with the server's disk) or both")
		cmd.Flags().StringVar(&storage, "storage", "", `the named S3 storage ("" or default: the agents' bucket)`)
		cmd.Flags().StringVar(&localPath, "local-path", api.DefaultConfLocalPath, "the local directory of the copies")
		cmd.Flags().IntVar(&localKeep, "local-keep", api.DefaultConfLocalKeep, "automatic copies of each file kept locally")
		cmd.Flags().IntVar(&localMaxMB, "local-max-mb", 0, "cap of the server's copies in --local-path, MB: past it the oldest automatic copies go, never a file's newest (0 no cap)")
	}

	set := &cobra.Command{
		Use:   "set <host> [--on|--off] [--every N] [--keep-days N] [--keep-min N] [--notify L]",
		Short: "Change one server's file backup policy (only the flags given)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, fs, err := fields(cmd)
			if err != nil {
				return err
			}
			if len(fs) == 0 {
				return errors.New("nothing to change: give --on, --off, --every, --keep-days, --keep-min, --notify, --skip, --extra-path, --extra-key, --location, --storage, --local-path, --local-keep or --local-max-mb")
			}
			got, err := cl().ApplyConfPolicy(cmd.Context(), api.ConfPolicyApply{Hosts: args, Policy: p, Fields: fs})
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(got)
			}
			fmt.Printf("%s: file backup %s, every %dm, keep %dd (min %d), %s, notify %s\n", got[0].Hostname,
				map[bool]string{true: "on", false: "off"}[got[0].Enabled], got[0].IntervalMin, got[0].KeepDays, got[0].KeepMin, whereText(got[0]), notifyText(got[0].Notify))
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
				fs = []string{"enabled", "interval_min", "keep_days", "keep_min", "notify", "off", "extra_keys", "files",
					"location", "storage", "local_path", "local_keep", "local_max_mb"}
				if withPaths {
					fs = append(fs, "extra_paths")
				}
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
	apply.Flags().StringVar(&copyFrom, "from", "", "copy every setting of this server (its file rules too) but its extra paths")
	apply.Flags().BoolVar(&withPaths, "with-paths", false, "with --from: its extra paths too")

	var (
		fOn, fOff, fReset bool
		fNotify           string
		fDays, fKeep      int
	)
	file := &cobra.Command{
		Use:   "file <host> <path> [--off|--on] [--notify L] [--keep-days N] [--keep-min N] [--reset]",
		Short: "Set one file's own rule: turn it off, or its own notify level and retention",
		Long: `A file without a rule follows the server's policy. --off stops copying the file (automatic
and manual file backups; admin in prod), --on copies it again. --notify, --keep-days and
--keep-min override the server's for this file; "default" or 0 goes back to the server's.
--reset drops the file's rule. conf files --host lists the files and their rules.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, path := args[0], args[1]
			if fOn && fOff {
				return errors.New("--on or --off, not both")
			}
			ps, err := cl().ListConfPolicies(cmd.Context(), host)
			if err != nil {
				return err
			}
			if len(ps) != 1 {
				return fmt.Errorf("no server %s", host)
			}
			p := ps[0]
			r := p.Rule(path)
			changed := fReset
			if fReset {
				r = api.ConfFileRule{Path: path}
			}
			if fOn || fOff {
				r.Off, changed = fOff, true
			}
			if cmd.Flags().Changed("notify") {
				if fNotify == "default" {
					fNotify = ""
				}
				r.Notify, changed = fNotify, true
			}
			if cmd.Flags().Changed("keep-days") {
				r.KeepDays, changed = fDays, true
			}
			if cmd.Flags().Changed("keep-min") {
				r.KeepMin, changed = fKeep, true
			}
			if !changed {
				return errors.New("nothing to change: give --off, --on, --notify, --keep-days, --keep-min or --reset")
			}
			var rules []api.ConfFileRule
			for _, x := range p.Files {
				if x.Path != path {
					rules = append(rules, x)
				}
			}
			rules = append(rules, r)
			got, err := cl().ApplyConfPolicy(cmd.Context(), api.ConfPolicyApply{Hosts: []string{host},
				Policy: api.ConfPolicy{Files: rules}, Fields: []string{"files"}})
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(got)
			}
			fmt.Printf("%s %s: %s\n", host, path, ruleText(got[0], path))
			return nil
		},
	}
	file.Flags().BoolVar(&fOff, "off", false, "stop copying this file (admin in prod)")
	file.Flags().BoolVar(&fOn, "on", false, "copy this file again")
	file.Flags().StringVar(&fNotify, "notify", "default", "Slack for a change by hand of this file: default (the server's), off, info, warning")
	file.Flags().IntVar(&fDays, "keep-days", 0, "days to keep this file's automatic copies (0: the server's)")
	file.Flags().IntVar(&fKeep, "keep-min", 0, "copies of this file always kept (0: the server's)")
	file.Flags().BoolVar(&fReset, "reset", false, "drop the file's rule: the server's policy again")

	c.AddCommand(show, set, apply, file)
	return c
}

// ruleText says how the policy treats the file at path.
// whereText is where a policy keeps the copies: s3:default, s3:archive, local:/backup/conf (keep 10), both.
func whereText(p api.ConfPolicy) string {
	s3 := "s3:default"
	if p.Storage != "" {
		s3 = "s3:" + p.Storage
	}
	local := fmt.Sprintf("local:%s (keep %d)", p.LocalPathOf(), p.LocalKeepOf())
	if p.LocalMaxMB > 0 {
		local = fmt.Sprintf("local:%s (keep %d, max %dMB)", p.LocalPathOf(), p.LocalKeepOf(), p.LocalMaxMB)
	}
	switch p.LocationOf() {
	case api.LocationLocal:
		return local
	case api.LocationBoth:
		return local + " + " + s3
	}
	return s3
}

func ruleText(p api.ConfPolicy, path string) string {
	r := p.Rule(path)
	if r.Off {
		return "off"
	}
	if r.Empty() {
		return "server's"
	}
	days, keepMin := p.KeepOf(path)
	return fmt.Sprintf("on, keep %dd (min %d), notify %s", days, keepMin, notifyText(p.NotifyOf(path)))
}

func confBackupCmd() *cobra.Command {
	c := &cobra.Command{Use: "backup", Short: "Manual file backups: every watched file copied now, kept until deleted"}

	var note string
	run := &cobra.Command{
		Use:   "run <host> --note <why>",
		Short: "Take a manual file backup (a conf_backup job)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, err := cl().CreateConfBackup(cmd.Context(), args[0], note)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cs)
			}
			fmt.Printf("file backup %s of %s: job %s (dbactl job wait %s)\n", cs.ID, cs.Hostname, cs.JobID, cs.JobID)
			return nil
		},
	}
	run.Flags().StringVar(&note, "note", "", "why it is taken (required)")
	_ = run.MarkFlagRequired("note")

	var host string
	var deleted bool
	list := &cobra.Command{
		Use:   "list [--host <host>] [--deleted]",
		Short: "List manual file backups, newest first",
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
		Short: "Show a manual file backup and its copies (dbactl conf show --host H --engine E <time> prints one)",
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
		Short: "Delete a manual file backup and its copies (operator; admin in prod)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, err := cl().DeleteConfBackup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cs)
			}
			fmt.Printf("file backup %s of %s deleted\n", cs.ID, cs.Hostname)
			return nil
		},
	}

	c.AddCommand(run, list, show, del)
	return c
}

func confRestoreCmd() *cobra.Command {
	var key, confirm string
	var restart, wait bool
	c := &cobra.Command{
		Use:   "restore <host> --key <copy> [--restart] [--confirm <host>] [--wait]",
		Short: "Write a file back from one of its copies (a conf_restore job)",
		Long: `Write a file back from one of its copies (dbactl conf history shows the keys).

The masked values (***) are filled in from the file as it is now; a copy with a masked value
the file no longer has is refused. The file is checked first (mysqld --validate-config, the
sections of mongod.conf, parsing), then copied into a manual file backup "복원 전: <key>",
then written with its owner and mode kept. --restart also restarts the package's service
(mysqld, mongod, an exporter) and puts the old file back if it does not come up.
Operator; admin and --confirm <host> in prod.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			j, err := cl().RestoreConf(ctx, api.ConfRestoreRequest{Hostname: args[0], Key: key, Restart: restart, Confirm: confirm})
			if err != nil {
				return err
			}
			if !wait {
				if asJSON {
					return printJSON(j)
				}
				fmt.Printf("restore of %s on %s: job %s (dbactl job wait %s)\n", key, args[0], j.ID, j.ID)
				return nil
			}
			d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
			if err != nil {
				return err
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			var r api.ConfRestoreResult
			_ = json.Unmarshal(d.Job.Result, &r)
			if asJSON {
				return printJSON(r)
			}
			switch {
			case !r.Changed:
				fmt.Printf("%s on %s is already the copy: nothing written\n", r.Path, args[0])
			case r.Restarted:
				fmt.Printf("wrote %s on %s and restarted %s (the file as it was: %s)\n", r.Path, args[0], r.Unit, r.Before)
			default:
				fmt.Printf("wrote %s on %s (the file as it was: %s); restart its service to use it\n", r.Path, args[0], r.Before)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&key, "key", "", "the copy to write back (dbactl conf history)")
	f.BoolVar(&restart, "restart", false, "restart the package's service after writing")
	f.StringVar(&confirm, "confirm", "", "the host name, required in prod")
	f.BoolVar(&wait, "wait", false, "wait for the job and print the result")
	_ = c.MarkFlagRequired("key")
	return c
}

func nonEmpty(xs []string) []string {
	var out []string
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// targetsText sums up what a policy watches: all installed packages, minus some, plus paths.
func targetsText(p api.ConfPolicy) string {
	t := "all"
	if len(p.Off) > 0 {
		t += " -" + strings.Join(p.Off, ",-")
	}
	if len(p.ExtraPaths) > 0 {
		t += fmt.Sprintf(" +%d path(s)", len(p.ExtraPaths))
	}
	off, own := 0, 0
	for _, r := range p.Files {
		if r.Off {
			off++
		} else {
			own++
		}
	}
	if off > 0 {
		t += fmt.Sprintf(" -%d file(s)", off)
	}
	if own > 0 {
		t += fmt.Sprintf(", %d file rule(s)", own)
	}
	return t
}
