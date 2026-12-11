package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// Server maintenance (docs/server-maintenance.md): recommended versions and the automatic
// minor upgrade.

func shortEVR(evr string) string {
	if i := strings.IndexByte(evr, ':'); i >= 0 {
		evr = evr[i+1:]
	}
	if i := strings.IndexByte(evr, '-'); i >= 0 {
		evr = evr[:i]
	}
	return evr
}

var pendingStates = map[string]string{
	api.PendingAvailable:      "available",
	api.PendingScheduled:      "scheduled",
	api.PendingRunning:        "running",
	api.PendingAuto:           "auto (skip: dbactl change cancel)",
	api.PendingNotRecommended: "newer than recommended",
}

func printMaintenance(mi api.MaintenanceInfo) {
	w := mi.Window
	if !mi.WindowSet {
		w += " (default)"
	}
	auto := map[string]string{api.AutoUpgradeOn: "on", api.AutoUpgradeOff: "off", "": "env default"}[mi.AutoUpgrade]
	eff := "off"
	if mi.AutoEffective {
		eff = "on"
	}
	fmt.Printf("%s\nwindow:        %s (Asia/Seoul)\nnext window:   %s ~ %s\nauto upgrade:  %s (%s; env default %v)\n",
		mi.Hostname, w, kst(&mi.NextStart), kst(&mi.NextEnd), eff, auto, mi.EnvAutoUpgrade)
	if len(mi.Pending) == 0 {
		fmt.Println("pending:       none")
		return
	}
	fmt.Println()
	t := table()
	fmt.Fprintln(t, "PROGRAM\tINSTALLED\tTO\tSTATE\tCHANGE\tSTART")
	for _, p := range mi.Pending {
		to := shortEVR(p.Target)
		if p.Recommended {
			to += " (recommended)"
		}
		start := "-"
		if p.NotBefore != nil {
			start = kst(p.NotBefore)
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\n", p.Program, shortEVR(p.Installed), to, pendingStates[p.State], orDash(p.ChangeID), start)
	}
	t.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func recommendCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "recommend",
		Short: "Recommended versions: the default to upgrade to and the target of automatic upgrades",
		Long: `A recommendation is per program and repository (one major for the engines). Version lists,
the pending maintenance of servers and rollouts offer it first; the automatic minor upgrade
upgrades to it (dev at once, stg 3 days later once every dev server has it, prod 6 days later
once every stg server has it). Without one, the newest build in the repository is offered and
nothing is upgraded automatically. A failed automatic upgrade halts it everywhere: set it
again to resume.`,
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List the recommendations",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rs, err := cl().Recommendations(cmd.Context())
			if err != nil || asJSON {
				return orJSON(rs, err)
			}
			t := table()
			fmt.Fprintln(t, "PROGRAM\tREPO\tVERSION\tSET BY\tSET AT\tHALTED")
			for _, r := range rs {
				halted := "-"
				if r.HaltedAt != nil {
					halted = kst(r.HaltedAt) + ": " + r.HaltReason
				}
				fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Program, r.Repo, r.Version, r.SetBy, kst(&r.SetAt), halted)
			}
			return t.Flush()
		},
	}
	var repo string
	set := &cobra.Command{
		Use:   "set <program> <version>",
		Short: "Recommend a version some server's repository lists (admin in every env; audited)",
		Example: `  dbactl recommend set node_exporter 1.9.1
  dbactl recommend set mysql 8.4.13
  dbactl recommend set mysql 2:8.4.13-1.DBA --repo mysql84`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := cl().Recommend(cmd.Context(), api.RecommendRequest{Program: args[0], Version: args[1], Repo: repo})
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			fmt.Printf("%s %s: recommended %s\n", r.Program, r.Repo, r.Version)
			return nil
		},
	}
	set.Flags().StringVar(&repo, "repo", "", "the repository, when the version is in more than one")
	clear := &cobra.Command{
		Use:   "clear <program> <repo>",
		Short: "Remove a recommendation (admin in every env; audited)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cl().ClearRecommendation(cmd.Context(), args[0], args[1]); err != nil {
				return err
			}
			fmt.Printf("%s %s: no recommendation\n", args[0], args[1])
			return nil
		},
	}
	c.AddCommand(list, set, clear)
	return c
}

func autoUpgradeCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "auto-upgrade",
		Short: "The automatic minor upgrade of tools, exporters and dba-agent (not engines)",
		Long: `When it is on for a server, an hour before its maintenance window the controller makes one
change upgrading every program (but the engine) whose recommended version (dbactl recommend)
is newer than the installed one and due in the server's env. The change shows as "auto" in
the server's pending maintenance; cancel it to skip that window. Off by default.`,
	}
	show := &cobra.Command{
		Use:   "show",
		Short: "Show the env defaults",
		RunE: func(cmd *cobra.Command, _ []string) error {
			es, err := cl().EnvAutoUpgrade(cmd.Context())
			if err != nil || asJSON {
				return orJSON(es, err)
			}
			t := table()
			fmt.Fprintln(t, "ENV\tDEFAULT\tSET BY\tSET AT")
			for _, e := range es {
				on, by, at := "off", "-", "-"
				if e.Enabled {
					on = "on"
				}
				if e.UpdatedBy != "" {
					by, at = e.UpdatedBy, kst(&e.UpdatedAt)
				}
				fmt.Fprintf(t, "%s\t%s\t%s\t%s\n", e.Env, on, by, at)
			}
			return t.Flush()
		},
	}
	env := &cobra.Command{
		Use:   "env <env> on|off",
		Short: "Set an env's default (admin in that env; audited)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[1] != "on" && args[1] != "off" {
				return fmt.Errorf("want on or off, not %q", args[1])
			}
			e, err := cl().SetEnvAutoUpgrade(cmd.Context(), api.Env(args[0]), args[1] == "on")
			if err != nil || asJSON {
				return orJSON(e, err)
			}
			fmt.Printf("%s: automatic upgrade %s by default\n", e.Env, args[1])
			return nil
		},
	}
	host := &cobra.Command{
		Use:   "host <host> on|off|env",
		Short: "Set a server's own setting, or follow its env (operator; turning it on in prod needs admin)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			mi, err := cl().SetAutoUpgrade(cmd.Context(), args[0], args[1])
			if err != nil || asJSON {
				return orJSON(mi, err)
			}
			on := "off"
			if mi.AutoEffective {
				on = "on"
			}
			fmt.Printf("%s: automatic upgrade %s (%s)\n", mi.Hostname, on, args[1])
			return nil
		},
	}
	c.AddCommand(show, env, host)
	return c
}
