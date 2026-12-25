package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
)

func configCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "conf",
		Aliases: []string{"config"},
		Short:   "file backup: copies of the installed packages' conf files (docs/conf-backup-redesign.md)",
		Long: `While a server's file backup policy is on (off by default: conf policy set), its agent compares
the conf files of every installed package (my.cnf, mongod.conf, the exporters', datadog,
agent.yaml, ...; conf files lists them) and the policy's extra paths every few minutes and
keeps a copy of every change in the backup bucket, with secrets masked. A manual file backup
(conf backup run) copies the files now and stays until it is deleted. Name a file with
--engine (the engine's server file) or --path. Times are UTC, written 20261210T031500Z (or
RFC 3339); a time means the copy in effect then. "config" is the old name of this command.`,
	}
	var q opclient.ConfigQuery
	flags := func(cmd *cobra.Command) {
		cmd.Flags().StringVar(&q.Host, "host", "", "host")
		cmd.Flags().StringVar(&q.Engine, "engine", "", "the engine's server file: mysql or mongodb")
		cmd.Flags().StringVar(&q.Path, "path", "", "a file by its absolute path (conf files lists them)")
		_ = cmd.MarkFlagRequired("host")
		cmd.MarkFlagsOneRequired("engine", "path")
		cmd.MarkFlagsMutuallyExclusive("engine", "path")
	}

	hist := &cobra.Command{
		Use:   "history --host <host> --engine mysql|mongodb | --path <file> [--since <time>]",
		Short: "List the changes, oldest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if q.Since != "" {
				t, err := parseConfigTime(q.Since)
				if err != nil {
					return err
				}
				q.Since = t.Format(time.RFC3339)
			}
			es, err := cl().ConfigHistory(cmd.Context(), q)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(es)
			}
			w := table()
			fmt.Fprintln(w, "DETECTED\tKIND\tCHANGE\tBY\tSHA256")
			for _, e := range es {
				by := "hand"
				if e.JobID != "" {
					by = e.JobID
				}
				sha := "-"
				if len(e.SHA256) >= 8 {
					sha = e.SHA256[:8]
				}
				kind := e.Kind
				if e.SetID != "" {
					kind += " " + e.SetID
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", e.DetectedAt.UTC().Format("20060102T150405Z"), kind, e.Change, by, sha)
			}
			return w.Flush()
		},
	}
	flags(hist)
	hist.Flags().StringVar(&q.Since, "since", "", "only changes from this time on")

	show := &cobra.Command{
		Use:   "show --host <host> --engine mysql|mongodb | --path <file> [<time> | --backup <id>]",
		Short: "Print a copy (default: the current one)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if q.Backup != "" {
					return errors.New("give a time or --backup, not both")
				}
				q.At = args[0]
			}
			s, err := cl().ConfigShow(cmd.Context(), q)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(s)
			}
			by := "by hand"
			if s.JobID != "" {
				by = "by job " + s.JobID
			}
			fmt.Printf("# %s on %s: %s %s at %s, mode %s (%s)\n", s.Path, q.Host, s.Change, by,
				s.DetectedAt.UTC().Format(time.RFC3339), s.Mode, s.Key)
			fmt.Print(s.Content)
			return nil
		},
	}
	flags(show)
	show.Flags().StringVar(&q.Backup, "backup", "", "the copy this backup was taken with")

	diff := &cobra.Command{
		Use:   "diff --host <host> --engine mysql|mongodb | --path <file> <time-a> [<time-b>]",
		Short: "Compare two copies option by option (default <time-b>: the current copy)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			q.From = args[0]
			if len(args) == 2 {
				q.To = args[1]
			}
			d, err := cl().ConfigDiff(cmd.Context(), q)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(d)
			}
			fmt.Printf("# %s → %s\n", d.From.Key, d.To.Key)
			if d.Error != "" {
				fmt.Printf("# no option diff: %s\n", d.Error)
			}
			if q.Unified {
				fmt.Print(d.Unified)
				return nil
			}
			if len(d.Options) == 0 && d.Error == "" {
				fmt.Println("no option changed")
			}
			for _, o := range d.Options {
				switch o.Kind {
				case "added":
					fmt.Printf("+ %s = %s\n", o.Key, o.New)
				case "removed":
					fmt.Printf("- %s = %s\n", o.Key, o.Old)
				default:
					fmt.Printf("~ %s = %s → %s\n", o.Key, o.Old, o.New)
				}
			}
			return nil
		},
	}
	flags(diff)
	diff.Flags().BoolVar(&q.Unified, "unified", false, "line by line instead of option by option")

	var filesHost string
	files := &cobra.Command{
		Use:   "files --host <host>",
		Short: "List the files of a server with copies, engines' first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			fs, err := cl().ListConfFiles(cmd.Context(), filesHost)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(fs)
			}
			w := table()
			fmt.Fprintln(w, "PACKAGE\tPATH\tCOPIES\tLAST\tCHANGE\tRULE")
			for _, f := range fs {
				p, last := f.Path, "-"
				if p == "" {
					p = "(" + f.Engine + ", --engine " + f.Engine + ")"
				}
				if !f.Last.IsZero() {
					last = f.Last.UTC().Format("20060102T150405Z")
				}
				change := f.Change
				if f.Missing {
					change = "missing"
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\n", f.Package, p, f.Copies, last, orDash(change), fileRuleText(f.Rule))
			}
			return w.Flush()
		},
	}
	files.Flags().StringVar(&filesHost, "host", "", "host")
	_ = files.MarkFlagRequired("host")

	c.AddCommand(hist, show, diff, files, confPolicyCmd(), confBackupCmd(), confRestoreCmd(), confApplyCmd())
	return c
}

func parseConfigTime(s string) (time.Time, error) {
	if t, err := time.Parse("20060102T150405Z", s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("%q: want 20261210T031500Z or RFC 3339", s)
	}
	return t, nil
}

// fileRuleText sums up a file's own rule ("-": the server's policy).
func fileRuleText(r api.ConfFileRule) string {
	if r.Off {
		return "off"
	}
	var parts []string
	if r.KeepDays > 0 {
		parts = append(parts, fmt.Sprintf("keep %dd", r.KeepDays))
	}
	if r.KeepMin > 0 {
		parts = append(parts, fmt.Sprintf("min %d", r.KeepMin))
	}
	if r.Notify != "" {
		parts = append(parts, "notify "+r.Notify)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}
