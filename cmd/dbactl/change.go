package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// parseItem reads program:action[:version][@repo]. The version may hold an epoch
// (2:8.4.13.1-1.DBA), so everything after the second colon is the version.
func parseItem(s string, down bool) (api.ChangeItem, error) {
	repo := ""
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s, repo = s[:i], s[i+1:]
		if repo == "" {
			return api.ChangeItem{}, fmt.Errorf("--item %q: empty repository after @", s)
		}
	}
	parts := strings.SplitN(s, ":", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return api.ChangeItem{}, fmt.Errorf("--item %q: want program:action[:version][@repo]", s)
	}
	it := api.ChangeItem{Program: parts[0], Action: parts[1], Repo: repo, AllowDowngrade: down}
	if len(parts) > 2 {
		it.Version = parts[2]
	}
	return it, nil
}

// kst shows change times in Asia/Seoul, the zone of the maintenance windows.
func kst(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	loc, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		loc = time.FixedZone("KST", 9*3600)
	}
	return t.In(loc).Format("2006-01-02 15:04 KST")
}

func changeCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "change",
		Short: "Install, update, remove, stop or start programs of one server, now or in its maintenance window",
		Long: `A change runs one job per chosen program, in a fixed order (engine, tools, exporters,
stops and removals, dba-agent last). A step starts only after the previous one succeeded;
the first step that does not succeed cancels the rest (docs/server-edit.md).

Programs: mysql, mongodb, postgresql, dba-agent, mysql-shell, mongodb-tools, mongosh,
postgresqltop, node_exporter, mysqld_exporter, mongodb_exporter, postgres_exporter. Actions: install, update, major, remove, stop, start.
major moves to the repository of another major (docs/major-upgrade.md): mysql:major@mysql97.

Examples:
  dbactl change plan  --host db-stg-01 --at maintenance --item mysql:update:8.4.13.1 --item node_exporter:install
  dbactl change apply --host db-stg-01 --at now --item mysqld_exporter:stop
  dbactl change apply --host db-dev-01 --at now --item mongodb:install:8.3.16@mongodb83
  dbactl change apply --host db-stg-01 --at maintenance --item mysql:major@mysql97`,
	}

	var host, at, confirm string
	var items []string
	var down, noConfBackup, dbBackup bool
	request := func() (api.ChangeRequest, error) {
		req := api.ChangeRequest{Hostname: host, When: at, Confirm: confirm, ConfBackup: !noConfBackup, DBBackup: dbBackup}
		for _, s := range items {
			it, err := parseItem(s, down)
			if err != nil {
				return req, err
			}
			req.Items = append(req.Items, it)
		}
		return req, nil
	}
	flags := func(cmd *cobra.Command, withConfirm bool) {
		f := cmd.Flags()
		f.StringVar(&host, "host", "", "server (required)")
		f.StringVar(&at, "at", api.ChangeMaintenance, "now | maintenance (the server's next maintenance window)")
		f.StringSliceVar(&items, "item", nil, "program:action[:version][@repo] (repeatable, required); the version may have an epoch: mysql:update:2:8.4.13.1-1.DBA")
		f.BoolVar(&down, "allow-downgrade", false, "allow versions lower than the installed ones")
		f.BoolVar(&noConfBackup, "no-conf-backup", false, "skip the manual file backup the change takes first")
		f.BoolVar(&dbBackup, "db-backup", false, "take a manual DB backup of each engine before its update or major upgrade (a failed backup cancels the rest)")
		if withConfirm {
			f.StringVar(&confirm, "confirm", "", "repeat the host name when the change needs it (prod, engine remove)")
		}
		_ = cmd.MarkFlagRequired("host")
		_ = cmd.MarkFlagRequired("item")
	}

	plan := &cobra.Command{
		Use:   "plan",
		Short: "Show the steps, start time and required role without creating the change",
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, err := request()
			if err != nil {
				return err
			}
			p, err := cl().PlanChange(cmd.Context(), req)
			if err != nil || asJSON {
				return orJSON(p, err)
			}
			printPlan(p)
			return nil
		},
	}
	flags(plan, false)

	apply := &cobra.Command{
		Use:   "apply",
		Short: "Create the change",
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, err := request()
			if err != nil {
				return err
			}
			ch, err := cl().CreateChange(cmd.Context(), req)
			if err != nil || asJSON {
				return orJSON(ch, err)
			}
			fmt.Printf("created change %s on %s: %d step(s), starts %s, window ends %s\n",
				ch.ID, ch.Hostname, len(ch.Steps), kst(&ch.NotBefore), kst(&ch.NotAfter))
			return nil
		},
	}
	flags(apply, true)

	var listHost string
	var active bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List changes, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cs, err := cl().ListChanges(cmd.Context(), listHost, active, 50)
			if err != nil || asJSON {
				return orJSON(cs, err)
			}
			w := table()
			fmt.Fprintln(w, "ID\tHOST\tSTATE\tSTEPS\tSTART\tBY\tMESSAGE")
			for _, ch := range cs {
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", ch.ID, ch.Hostname, ch.State, len(ch.Steps), kst(&ch.NotBefore), ch.CreatedBy, ch.Message)
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&listHost, "host", "", "only this server")
	list.Flags().BoolVar(&active, "active", false, "only changes that are not done")

	get := &cobra.Command{
		Use:   "get <id>",
		Short: "Show a change and its steps",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ch, err := cl().GetChange(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(ch, err)
			}
			fmt.Printf("change %s on %s (%s): %s\n", ch.ID, ch.Hostname, ch.Env, ch.State)
			fmt.Printf("  by %s at %s, %s: %s ~ %s\n", ch.CreatedBy, kst(&ch.CreatedAt), ch.When, kst(&ch.NotBefore), kst(&ch.NotAfter))
			if ch.Message != "" {
				fmt.Printf("  %s\n", ch.Message)
			}
			w := table()
			fmt.Fprintln(w, "STEP\tPROGRAM\tACTION\tJOB\tSTATE\tMESSAGE")
			for i, st := range ch.Steps {
				id, state, msg := "", "", ""
				if i < len(ch.Jobs) {
					id, state, msg = ch.Jobs[i].ID, string(ch.Jobs[i].State), ch.Jobs[i].Message
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", st.Step, st.Program, st.Action, id, state, msg)
			}
			return w.Flush()
		},
	}
	cancel := &cobra.Command{
		Use:   "cancel <id>",
		Short: "Cancel the steps that have not started",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ch, err := cl().CancelChange(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(ch, err)
			}
			fmt.Printf("change %s: %s\n", ch.ID, ch.State)
			return nil
		},
	}
	c.AddCommand(plan, apply, list, get, cancel)
	return c
}

func printPlan(p api.ChangePlan) {
	fmt.Printf("%s (%s), maintenance window %s\n", p.Hostname, p.Env, p.Window)
	fmt.Printf("start %s, window ends %s", kst(&p.NotBefore), kst(&p.NotAfter))
	if p.InWindow {
		fmt.Print(" (inside the window now)")
	}
	fmt.Println()
	w := table()
	fmt.Fprintln(w, "STEP\tPROGRAM\tACTION\tFROM\tTO\tJOB\tMIN LEFT\tIMPACT")
	for _, s := range p.Steps {
		impact := s.Impact
		if s.Auto != "" {
			impact += " [" + s.Auto + "]"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%dm\t%s\n", s.Step, s.Program, s.Action, s.From, s.To, s.Type, s.MinLeftMinutes, impact)
	}
	_ = w.Flush()
	if p.MinRole != "" {
		need := string(p.MinRole)
		if p.NeedConfirm {
			need += ", --confirm " + p.Hostname
		}
		fmt.Printf("needs: %s in %s\n", need, p.Env)
	}
	for _, b := range p.Blocks {
		fmt.Printf("BLOCKED: %s\n", b)
	}
}
