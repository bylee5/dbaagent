package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// Log searches and login-failure exceptions (docs/log-collection.md 5.4, 9, 11.4, 12).

// logFilters are the flags every search takes.
type logFilters struct {
	env, host, since, until string
}

func (f *logFilters) bind(c *cobra.Command) {
	c.Flags().StringVar(&f.env, "env", "", "only this env (prod, stg, dev); default every env you may view")
	c.Flags().StringVar(&f.host, "host", "", "only this server")
	c.Flags().StringVar(&f.since, "since", "-1h", "from: -30m, -1h, -7d, RFC 3339 or \"YYYY-MM-DD HH:MM\" (KST)")
	c.Flags().StringVar(&f.until, "until", "", "to (default now), same forms as --since")
}

func (f *logFilters) values() url.Values {
	q := url.Values{}
	for k, v := range map[string]string{"env": f.env, "host": f.host, "since": f.since, "until": f.until} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q
}

func setIf(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}

// oneLine folds a body to one line of at most n runes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func hiddenNote(r api.LogQueryResult) {
	if r.Hidden {
		fmt.Fprintln(os.Stderr, "prod statement bodies are left out: they take the operator role in prod")
	}
	if r.More {
		fmt.Fprintln(os.Stderr, "more rows: narrow the period or the filters")
	}
}

func logSearchCmd() *cobra.Command {
	var f logFilters
	var source, q, level string
	c := &cobra.Command{
		Use:     "search",
		Short:   "Search the logs table (error, mongod, OS logs), newest first, 100 rows",
		Example: "  dbactl log search --host db-prod-01 --since -1h --level error",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v := f.values()
			setIf(v, "source", source)
			setIf(v, "q", q)
			setIf(v, "level", level)
			r, err := cl().LogQuery(cmd.Context(), "search", v)
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			w := table()
			fmt.Fprintln(w, "TIME (KST)\tHOST\tSOURCE\tLEVEL\tCODE\tMESSAGE")
			for _, l := range r.Logs {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", kst(&l.TS), l.Host, l.Source, l.Level, l.Code, oneLine(l.Message, 160))
			}
			hiddenNote(r)
			return w.Flush()
		},
	}
	f.bind(c)
	c.Flags().StringVar(&source, "source", "", "only this source (mysql_error, mongod, journal:system, rds:<source>/error …)")
	c.Flags().StringVar(&q, "q", "", "the message contains this (case ignored)")
	c.Flags().StringVar(&level, "level", "", "this level and above: fatal, error, warning, info, debug")
	return c
}

func logSlowCmd() *cobra.Command {
	var f logFilters
	var top int
	var fp string
	c := &cobra.Command{
		Use:   "slow",
		Short: "Slow queries by fingerprint (count, total and p95 time), or the queries of one fingerprint",
		Example: `  dbactl log slow --host db-prod-01 --since -24h --top 20
  dbactl log slow --host db-prod-01 --fingerprint 1234567890`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v := f.values()
			setIf(v, "fingerprint", fp)
			if top > 0 {
				v.Set("top", strconv.Itoa(top))
			}
			r, err := cl().LogQuery(cmd.Context(), "slow", v)
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			w := table()
			if fp != "" {
				fmt.Fprintln(w, "TIME (KST)\tHOST\tUSER\tDB\tMS\tROWS SENT\tROWS EXAMINED\tQUERY")
				for _, s := range r.SlowRow {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%.0f\t%d\t%d\t%s\n", kst(&s.TS), s.Host, s.User, s.DB, s.DurationMS, s.RowsSent,
						s.RowsExamined, oneLine(s.Query, 160))
				}
			} else {
				fmt.Fprintln(w, "FINGERPRINT\tCOUNT\tTOTAL MS\tP95 MS\tLAST (KST)\tHOST\tQUERY")
				for _, s := range r.Slow {
					fmt.Fprintf(w, "%s\t%d\t%.0f\t%.0f\t%s\t%s\t%s\n", s.Fingerprint, s.Count, s.TotalMS, s.P95MS, kst(&s.Last), s.Host,
						oneLine(s.Text, 120))
				}
			}
			hiddenNote(r)
			return w.Flush()
		},
	}
	f.bind(c)
	c.Flags().IntVar(&top, "top", 0, "how many fingerprints (default 20, at most 200)")
	c.Flags().StringVar(&fp, "fingerprint", "", "list the queries of this fingerprint")
	return c
}

func logQueriesCmd() *cobra.Command {
	var f logFilters
	var kind, user, op, db, client, group string
	c := &cobra.Command{
		Use:   "queries",
		Short: "Query records of general and audit logs, and login failures of every engine (op FAILED_CONNECT)",
		Example: `  dbactl log queries --host db-prod-01 --kind audit --op FAILED_CONNECT --since -24h
  dbactl log queries --env prod --op FAILED_CONNECT --since -1h --group client`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v := f.values()
			for k, val := range map[string]string{"kind": kind, "user": user, "op": op, "db": db, "client": client, "group": group} {
				setIf(v, k, val)
			}
			r, err := cl().LogQuery(cmd.Context(), "queries", v)
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			w := table()
			if group != "" {
				fmt.Fprintf(w, "%s\tCOUNT\tHOSTS\tUSERS\tLAST (KST)\n", strings.ToUpper(group))
				for _, g := range r.Groups {
					fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\n", g.Key, g.Count, g.Hosts, g.Users, kst(&g.Last))
				}
			} else {
				fmt.Fprintln(w, "TIME (KST)\tHOST\tKIND\tUSER\tCLIENT\tCONN\tOP\tDB\tRET\tQUERY")
				for _, q := range r.Queries {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%d\t%s\n", kst(&q.TS), q.Host, q.Kind, q.User, q.Client, q.ConnID, q.Op,
						q.DB, q.Retcode, oneLine(q.Query, 120))
				}
			}
			hiddenNote(r)
			return w.Flush()
		},
	}
	f.bind(c)
	c.Flags().StringVar(&kind, "kind", "", "general or audit")
	c.Flags().StringVar(&user, "user", "", "only this user")
	c.Flags().StringVar(&op, "op", "", "only this op (FAILED_CONNECT, CONNECT, QUERY, Query …)")
	c.Flags().StringVar(&db, "db", "", "only this database")
	c.Flags().StringVar(&client, "client", "", "only this client address")
	c.Flags().StringVar(&group, "group", "", "count by client or user instead of listing")
	return c
}

func logChangesCmd() *cobra.Command {
	var f logFilters
	var kind, category, object string
	var graph bool
	c := &cobra.Command{
		Use:   "changes",
		Short: "binlog and oplog changes: summaries, DDL, big transactions and security events",
		Example: `  dbactl log changes --host db-prod-01 --since -1h
  dbactl log changes --host db-prod-01 --kind security --since -7d
  dbactl log changes --host db-prod-01 --per-table`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v := f.values()
			for k, val := range map[string]string{"kind": kind, "category": category, "object": object} {
				setIf(v, k, val)
			}
			if graph {
				v.Set("view", "graph")
			}
			r, err := cl().LogQuery(cmd.Context(), "changes", v)
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			w := table()
			if graph {
				// rows written per table over the period
				tot := map[string]uint64{}
				for _, ch := range r.Changes {
					tot[strings.TrimPrefix(ch.DB+"."+ch.Object, ".")] += ch.Rows
				}
				names := make([]string, 0, len(tot))
				for n := range tot {
					names = append(names, n)
				}
				sort.Slice(names, func(i, j int) bool { return tot[names[i]] > tot[names[j]] })
				fmt.Fprintln(w, "TABLE\tROWS")
				for _, n := range names {
					fmt.Fprintf(w, "%s\t%d\n", n, tot[n])
				}
				return w.Flush()
			}
			fmt.Fprintln(w, "TIME (KST)\tHOST\tKIND\tCATEGORY\tOBJECT\tOP\tROWS\tCONN/SESSION\tSTATEMENT")
			for _, ch := range r.Changes {
				who := ch.Session
				if ch.ConnID != 0 {
					who = strconv.FormatUint(ch.ConnID, 10)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", kst(&ch.TS), ch.Host, ch.Kind, ch.Category,
					strings.TrimPrefix(ch.DB+"."+ch.Object, "."), ch.Op, ch.Rows, oneLine(who, 30), oneLine(ch.Statement, 120))
			}
			hiddenNote(r)
			return w.Flush()
		},
	}
	f.bind(c)
	c.Flags().StringVar(&kind, "kind", "", "summary, ddl, big_txn or security")
	c.Flags().StringVar(&category, "category", "", "security category: dcl, system_table, destroy, routine, user_admin")
	c.Flags().StringVar(&object, "object", "", "only this table or collection (name or db.name)")
	c.Flags().BoolVar(&graph, "per-table", false, "rows written per table over the period")
	return c
}

func logAuthExceptionCmd() *cobra.Command {
	c := &cobra.Command{Use: "auth-exception", Short: "Known repeated login failures the surge alert leaves out (11.4)"}
	print := func(list []api.LogAuthException) error {
		w := table()
		fmt.Fprintln(w, "ID\tENV\tHOST\tUSER\tCLIENT\tEXPIRES (KST)\tBY\tNOTE")
		for _, e := range list {
			exp := kst(&e.ExpiresAt)
			if time.Now().After(e.ExpiresAt) {
				exp += " (expired)"
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.Env, dash(e.Host), dash(e.User), dash(e.Client), exp, e.UpdatedBy, e.Note)
		}
		return w.Flush()
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List the exceptions of the envs you may view",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := cl().ListLogAuthExceptions(cmd.Context())
			if err != nil || asJSON {
				return orJSON(l, err)
			}
			return print(l)
		},
	}
	var req api.LogAuthExceptionRequest
	var env string
	add := &cobra.Command{
		Use:     "add",
		Short:   "Leave a user or an address out of the alert until it expires (operator of the env; audited)",
		Example: "  dbactl log auth-exception add --env prod --host db-prod-01 --user mon --client 10.0.1.5 --expires 7d --note 'old password'",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req.Env = api.Env(env)
			if req.Env == "" && req.Host != "" {
				if as, err := cl().ListAgents(cmd.Context()); err == nil {
					for _, a := range as {
						if a.Hostname == req.Host {
							req.Env = a.Env
						}
					}
				}
			}
			e, err := cl().AddLogAuthException(cmd.Context(), req)
			if err != nil || asJSON {
				return orJSON(e, err)
			}
			return print([]api.LogAuthException{e})
		},
	}
	add.Flags().StringVar(&env, "env", "", "env (default the env of --host)")
	add.Flags().StringVar(&req.Host, "host", "", "only this server (default every server of the env)")
	add.Flags().StringVar(&req.User, "user", "", "the user that fails")
	add.Flags().StringVar(&req.Client, "client", "", "the address it fails from")
	add.Flags().StringVar(&req.Expires, "expires", "", "how long: 12h, 7d (at most 90d) or an RFC 3339 time")
	add.Flags().StringVar(&req.Note, "note", "", "why")
	_ = add.MarkFlagRequired("expires")
	rm := &cobra.Command{
		Use:   "rm <id>",
		Short: "Remove an exception (operator of the env; audited)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("id %q: a number", args[0])
			}
			return cl().DeleteLogAuthException(cmd.Context(), id)
		},
	}
	c.AddCommand(list, add, rm)
	return c
}

// printAuditStatus shows each MySQL server's server_audit variables (11.2, --audit).
func printAuditStatus(list []api.LogStatus) error {
	w := table()
	fmt.Fprintln(w, "ENV\tHOST\tAUDIT\tEVENTS\tREPORTED\tNOTE")
	for _, s := range list {
		if s.Source != api.LogSrcMySQLAuditVars {
			continue
		}
		var vars map[string]string
		_ = json.Unmarshal(s.Cursor, &vars)
		on, events := vars["server_audit_logging"], vars["server_audit_events"]
		note := s.Error
		if s.Error == "" && len(vars) == 0 {
			note = "server_audit plugin not loaded"
		}
		at := s.UpdatedAt
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Env, s.Hostname, dash(on), dash(events), kst(&at), note)
	}
	return w.Flush()
}
