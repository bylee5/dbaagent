package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// ---------- web accounts (docs/webui.md 4.1) ----------

func webCmd() *cobra.Command {
	c := &cobra.Command{Use: "web", Short: "Web UI accounts (admin only)"}
	user := &cobra.Command{Use: "user", Short: "Manage web UI accounts; the ID is the operator's OS user name"}

	printTemp := func(p api.WebUserPassword, what string) error {
		if asJSON {
			return printJSON(p)
		}
		fmt.Printf("%s %s\ntemporary password: %s\n", what, p.User, p.TempPassword)
		fmt.Println("it is shown only now; the user must change it and register an OTP app at the first login")
		return nil
	}
	add := &cobra.Command{
		Use:   "add <user>",
		Short: "Create a web account with a temporary password",
		Long:  "The user must already have a role (dbactl role set). You must be admin in every env the user has a role in.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, a []string) error {
			p, err := cl().CreateWebUser(cmd.Context(), a[0])
			if err != nil {
				return err
			}
			return printTemp(p, "created")
		},
	}
	var totp bool
	reset := &cobra.Command{
		Use:   "reset <user>",
		Short: "Set a new temporary password and unlock; --totp also clears the OTP app",
		Long:  "Ends every session of the user. Use --totp when the user lost the phone or token.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, a []string) error {
			p, err := cl().ResetWebUser(cmd.Context(), a[0], totp)
			if err != nil {
				return err
			}
			what := "reset"
			if totp {
				what = "reset (OTP cleared)"
			}
			return printTemp(p, what)
		},
	}
	reset.Flags().BoolVar(&totp, "totp", false, "also clear the registered OTP app")
	setDisabled := func(use, short string, disabled bool) *cobra.Command {
		return &cobra.Command{
			Use: use + " <user>", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, a []string) error {
				if err := cl().SetWebUserDisabled(cmd.Context(), a[0], disabled); err != nil {
					return err
				}
				fmt.Printf("%s %sd\n", a[0], use)
				return nil
			},
		}
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List web accounts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			us, err := cl().ListWebUsers(cmd.Context())
			if err != nil || asJSON {
				return jsonOr(us, err)
			}
			w := table()
			fmt.Fprintln(w, "USER\tSTATE\tOTP\tSESSIONS\tLAST LOGIN\tCREATED BY")
			for _, u := range us {
				state := "active"
				switch {
				case u.Disabled:
					state = "disabled"
				case u.LockedUntil != nil:
					state = "locked until " + u.LockedUntil.Local().Format("15:04")
				case u.MustChangePassword:
					state = "temporary password"
				}
				otp := "-"
				if u.Enrolled {
					otp = "registered"
				}
				last := "-"
				if u.LastLoginAt != nil {
					last = u.LastLoginAt.Local().Format("2006-01-02 15:04")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", u.User, state, otp, u.Sessions, last, u.CreatedBy)
			}
			return w.Flush()
		},
	}
	user.AddCommand(add, reset, setDisabled("disable", "Disable an account and end its sessions", true),
		setDisabled("enable", "Enable a disabled account", false), list)
	c.AddCommand(user)
	return c
}

func jsonOr(v any, err error) error {
	if err != nil {
		return err
	}
	return printJSON(v)
}

// ---------- audit log ----------

func auditCmd() *cobra.Command {
	c := &cobra.Command{Use: "audit", Short: "Read the audit log"}
	var q opclient.AuditQuery
	var env, since, until string
	list := &cobra.Command{
		Use:     "list",
		Short:   "List audit entries, newest first",
		Example: "  dbactl audit list --actor alice --since -24h\n  dbactl audit list --action web.login_failed",
		RunE: func(cmd *cobra.Command, _ []string) error {
			q.Env = api.Env(env)
			var err error
			if q.Since, err = pastTime(since); err != nil {
				return err
			}
			if q.Until, err = pastTime(until); err != nil {
				return err
			}
			es, err := cl().ListAudit(cmd.Context(), q)
			if err != nil || asJSON {
				return jsonOr(es, err)
			}
			w := table()
			fmt.Fprintln(w, "ID\tTIME\tACTOR\tACTION\tTARGET\tENV\tPARAMS")
			for _, e := range es {
				p := strings.TrimSpace(string(e.Params))
				if p == "null" {
					p = ""
				}
				if len(p) > 120 {
					p = p[:117] + "..."
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.Time.Local().Format("2006-01-02 15:04:05"),
					e.Actor, e.Action, e.Target, e.Env, p)
			}
			return w.Flush()
		},
	}
	f := list.Flags()
	f.StringVar(&q.Actor, "actor", "", "who (OS user, schedule, agent:<host>)")
	f.StringVar(&q.Action, "action", "", "e.g. job.create, web.login, secret.read")
	f.StringVar(&q.Target, "target", "", "job ID, host or user")
	f.StringVar(&env, "env", "", "prod, stg or dev")
	f.StringVar(&since, "since", "", "RFC 3339 time or -duration (-24h)")
	f.StringVar(&until, "until", "", "RFC 3339 time or -duration")
	f.Int64Var(&q.Before, "before", 0, "only entries older than this ID (paging)")
	f.IntVar(&q.Limit, "limit", 100, "at most this many (max 500)")
	c.AddCommand(list)
	return c
}

func alertCmd() *cobra.Command {
	c := &cobra.Command{Use: "alert", Short: "Read the alert log: what the controller sent to Slack and how it went (DESIGN 9.6)"}
	var q opclient.AlertQuery
	var since, until string
	list := &cobra.Command{
		Use:     "list",
		Short:   "List alerts, newest first",
		Example: "  dbactl alert list --since -24h\n  dbactl alert list --status failed\n  dbactl alert list --env prod --q db-prod-01",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			if q.Since, err = pastTime(since); err != nil {
				return err
			}
			if q.Until, err = pastTime(until); err != nil {
				return err
			}
			as, err := cl().ListAlerts(cmd.Context(), q)
			if err != nil || asJSON {
				return jsonOr(as, err)
			}
			w := table()
			fmt.Fprintln(w, "ID	TIME	ENV	HOST	SEVERITY	STATUS	CHANNEL	TRIES	TEXT")
			for _, a := range as {
				env := string(a.Env)
				if env == "" {
					env = "global"
				}
				status := a.Status
				if a.Error != "" {
					status += " (" + a.Error + ")"
				}
				text := strings.ReplaceAll(a.Text, "\n", " ")
				if r := []rune(text); len(r) > 100 {
					text = string(r[:97]) + "..."
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", a.ID, a.At.Local().Format("2006-01-02 15:04:05"), env,
					orElse(a.Host, "-"), a.Severity, status, orElse(a.Channel, "-"), a.Attempts, text)
			}
			return w.Flush()
		},
	}
	f := list.Flags()
	f.StringVar(&q.Env, "env", "", "prod, stg, dev or global")
	f.StringVar(&q.Severity, "severity", "", "info, warning or critical")
	f.StringVar(&q.Status, "status", "", "queued, sent, failed, dropped, no_channel or off")
	f.StringVar(&q.Text, "q", "", "text contains (case ignored)")
	f.StringVar(&since, "since", "", "RFC 3339 time or -duration (-24h)")
	f.StringVar(&until, "until", "", "RFC 3339 time or -duration")
	f.Int64Var(&q.Before, "before", 0, "only alerts older than this ID (paging)")
	f.IntVar(&q.Limit, "limit", 100, "at most this many (max 500)")
	var prompt bool
	summary := &cobra.Command{
		Use:     "summary <alert-id>",
		Short:   "Show the model's summary of an alert: what happened, evidence lines, jobs at the time, where to look (log-collection.md 10)",
		Example: "  dbactl alert summary 1234\n  dbactl alert summary 1234 --prompt   # also the log lines sent to the model",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("alert id: %w", err)
			}
			ss, err := cl().AlertSummaries(cmd.Context(), id)
			if err != nil || asJSON {
				return jsonOr(ss, err)
			}
			if len(ss) == 0 {
				fmt.Println("no summary (only warning and critical alerts about a server are summarized, when the model API key is set)")
				return nil
			}
			for _, s := range ss {
				posted := "not posted"
				if s.Posted {
					posted = "posted in the Slack thread"
				}
				fmt.Printf("summary %d  %s  %s  %s  %s  tokens in %d / out %d  input %d bytes  %s\n", s.ID,
					s.At.Local().Format("2006-01-02 15:04:05"), s.Host, s.Status, orElse(s.Model, "-"), s.InputTokens, s.OutputTokens,
					s.InputBytes, posted)
				if s.Error != "" {
					fmt.Println("error:", s.Error)
				}
				if s.Response != "" {
					fmt.Println()
					fmt.Println(s.Response)
				}
				if prompt {
					fmt.Println()
					if s.Prompt == "" {
						fmt.Println("(prompt hidden: prod log lines need the prod operator role)")
					} else {
						fmt.Println(s.Prompt)
					}
				}
				fmt.Println()
			}
			return nil
		},
	}
	summary.Flags().BoolVar(&prompt, "prompt", false, "also print the input sent to the model")
	c.AddCommand(list, summary)
	return c
}

// pastTime parses RFC 3339 or "-24h" (that long ago).
func pastTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if strings.HasPrefix(s, "-") {
		d, err := time.ParseDuration(s[1:])
		if err != nil {
			return time.Time{}, err
		}
		return time.Now().Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("time must be RFC3339 (2026-12-09T03:00:00+09:00) or -duration (-24h): %w", err)
	}
	return t, nil
}
