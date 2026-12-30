package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// log analysis (docs/log-collection.md 12).

func logCmd() *cobra.Command {
	c := &cobra.Command{Use: "log", Short: "Log analysis: which logs each server sends to ClickHouse, and how it goes"}
	c.AddCommand(logPolicyCmd(), logStatusCmd(), logSecretCmd(), logSourceCmd(), logRDSCmd(), logEC2Cmd(), logCollectorCmd(),
		logSearchCmd(), logSlowCmd(), logQueriesCmd(), logChangesCmd(), logAuthExceptionCmd())
	return c
}

func logPolicyCmd() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "Local log collection per server (off until turned on)"}
	get := &cobra.Command{
		Use:   "get [<host>]",
		Short: "Show the policies of every server, or of one",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := ""
			if len(args) == 1 {
				host = args[0]
			}
			ps, err := cl().ListLogPolicies(cmd.Context(), host)
			if err != nil || asJSON {
				return orJSON(ps, err)
			}
			w := table()
			fmt.Fprintln(w, "ENV\tHOST\tENABLED\tSOURCES\tBACKFILL\tMAX/S\tUPDATED")
			for _, p := range ps {
				upd := "-"
				if !p.Builtin {
					upd = p.UpdatedBy + " " + p.UpdatedAt.UTC().Format(time.RFC3339)
				}
				lim := "default"
				if p.MaxLinesPerSec > 0 {
					lim = fmt.Sprint(p.MaxLinesPerSec)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%dh\t%s\t%s\n", p.Env, p.Hostname, yesNo(p.Enabled), strings.Join(p.Sources, ","),
					p.BackfillHours, lim, upd)
			}
			return w.Flush()
		},
	}
	var (
		enable, disable bool
		sources         []string
		add, drop       []string
		backfill, max   int
	)
	set := &cobra.Command{
		Use:   "set <host>",
		Short: "Change a server's policy (operator of its env; audited)",
		Long: "Sources: " + strings.Join(api.LogLocalSources, ", ") + `.
general and audit are read only where MySQL writes them; journal:* only where systemd is.`,
		Example: `  dbactl log policy set db1 --enable
  dbactl log policy set db1 --sources mysql_error,mysql_slow,journal:system --backfill-hours 2
  dbactl log policy set db1 --drop mysql_general`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if enable && disable {
				return errors.New("--enable or --disable, not both")
			}
			p, err := cl().GetLogPolicy(ctx, args[0])
			if err != nil {
				return err
			}
			fl := cmd.Flags()
			if enable || disable {
				p.Enabled = enable
			}
			if fl.Changed("sources") {
				p.Sources = sources
			}
			for _, s := range add {
				if !containsString(p.Sources, s) {
					p.Sources = append(p.Sources, s)
				}
			}
			for _, s := range drop {
				out := p.Sources[:0]
				for _, x := range p.Sources {
					if x != s {
						out = append(out, x)
					}
				}
				p.Sources = out
			}
			if fl.Changed("backfill-hours") {
				p.BackfillHours = backfill
			}
			if fl.Changed("max-lines-per-sec") {
				p.MaxLinesPerSec = max
			}
			p, err = cl().PutLogPolicy(ctx, p)
			if err != nil || asJSON {
				return orJSON(p, err)
			}
			fmt.Printf("%s %s: enabled=%s sources=%s\n", p.Env, p.Hostname, yesNo(p.Enabled), strings.Join(p.Sources, ","))
			return nil
		},
	}
	f := set.Flags()
	f.BoolVar(&enable, "enable", false, "turn collection on")
	f.BoolVar(&disable, "disable", false, "turn collection off")
	f.StringSliceVar(&sources, "sources", nil, "the sources to read (replaces the list)")
	f.StringSliceVar(&add, "add", nil, "add sources")
	f.StringSliceVar(&drop, "drop", nil, "remove sources")
	f.IntVar(&backfill, "backfill-hours", 0, "on first start read this many hours back (0: from the end, at most 168)")
	f.IntVar(&max, "max-lines-per-sec", 0, "rows per second per source (0: default 5000, general 2000)")
	c.AddCommand(get, set)
	return c
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func logStatusCmd() *cobra.Command {
	var audit bool
	c := &cobra.Command{
		Use:   "status [<host>]",
		Short: "Show each log source of each server: state, lag, rows sent, last error",
		Long: `Show each log source of each server: state, lag, rows sent, last error.
--audit shows instead each MySQL server's server_audit variables as the server runs them
(read every minute while a MySQL log source is on; never changed by dba-agent).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := ""
			if len(args) == 1 {
				host = args[0]
			}
			list, err := cl().ListLogStatus(cmd.Context(), host)
			if err != nil || asJSON {
				return orJSON(list, err)
			}
			if audit {
				return printAuditStatus(list)
			}
			w := table()
			fmt.Fprintln(w, "ENV\tHOST\tSOURCE\tSTATE\tLAG\tLAST SENT\tROWS\tGAPS\tREPORTED\tFILE / ERROR")
			for _, s := range list {
				if s.Source == api.LogSrcMySQLAuditVars {
					continue
				}
				last := "-"
				if s.LastSentAt != nil {
					last = kst(s.LastSentAt)
				}
				note := s.File
				if s.Error != "" {
					note = s.Error
				}
				at := s.UpdatedAt
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%.0fs\t%s\t%d\t%d\t%s\t%s\n", s.Env, s.Hostname, s.Source, s.State, s.LagSec, last,
					s.Lines, s.Gaps, kst(&at), note)
			}
			return w.Flush()
		},
	}
	c.Flags().BoolVar(&audit, "audit", false, "show the MySQL server_audit variables of each server (11.2)")
	return c
}

func logSecretCmd() *cobra.Command {
	c := &cobra.Command{Use: "secret", Short: "ClickHouse account passwords, the Slack tokens and the model API key kept in the vault (docs/log-collection.md 5.1, 6.5, 10)"}
	print := func(list []api.LogSecretStatus) error {
		w := table()
		fmt.Fprintln(w, "NAME\tSET\tVERSION\tBY\tAT")
		for _, s := range list {
			if !s.Set {
				fmt.Fprintf(w, "%s\tno\t-\t-\t-\n", s.Name)
				continue
			}
			fmt.Fprintf(w, "%s\tyes\t%d\t%s\t%s\n", s.Name, s.Version, s.SetBy, kst(s.SetAt))
		}
		return w.Flush()
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "Show which passwords are set (never the values)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := cl().LogSecrets(cmd.Context())
			if err != nil || asJSON {
				return orJSON(list, err)
			}
			return print(list)
		},
	}
	set := &cobra.Command{
		Use:   "set <name>",
		Short: "Store a password, token or key read from standard input (admin; audited)",
		Long: `Names: clickhouse.relay (the relay), clickhouse.events, clickhouse.reader,
clickhouse.ingest.collector (the collector agent), clickhouse.ingest.<env> (direct sink of an env).
slack.bot_token, slack.app_token (Socket Mode), anthropic.api_key (alert summaries).
mssql.<source>: the password of an rds source's MSSQL audit login (mssql_audit_user).
clickhouse.ingest.<env> takes an admin of that env, the others an admin of every env.`,
		Example: `  read -rs P && printf %s "$P" | dbactl log secret set clickhouse.relay`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := readKey(os.Stdin)
			if err != nil {
				return err
			}
			list, err := cl().SetLogSecret(cmd.Context(), args[0], v)
			if err != nil || asJSON {
				return orJSON(list, err)
			}
			return print(list)
		},
	}
	c.AddCommand(status, set)
	return c
}
