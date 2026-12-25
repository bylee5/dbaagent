package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

func rolloutCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "rollout",
		Short: "Install, update, remove, stop or start one program on many servers",
		Long: `A rollout makes one change per server for one program action and runs them a few at a
time: max-parallel servers at once (default 1), dev before stg before prod, and when a
server fails the servers that have not started are canceled (docs/package-view.md 6).
Servers that are busy, not allowed or have nothing to do are left out.

Engine install, remove and stop are not rolled out: use dbactl change, one server at a time.
The config action sets engine options with config_apply on every server (--set name=value,
--restart; docs/config-apply.md 11).

Examples:
  dbactl rollout plan  --program node_exporter --action update --env dev,stg,prod --at now
  dbactl rollout apply --program mysql --action update --version 8.4.13.1 --hosts db-stg-01,db-prod-01 --at maintenance --confirm prod
  dbactl rollout apply --program mysql --action config --set long_query_time=2 --env dev,stg --at now`,
	}

	var req api.RolloutRequest
	var hosts, envs, sets []string
	request := func(cmd *cobra.Command) (api.RolloutRequest, error) {
		r := req
		r.Hosts = nil
		r.Settings = nil
		for _, kv := range sets {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return r, fmt.Errorf("--set %q: want name=value", kv)
			}
			if r.Settings == nil {
				r.Settings = map[string]string{}
			}
			r.Settings[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		if (r.Action == api.ActionConfig) != (len(r.Settings) > 0) {
			return r, fmt.Errorf("--set goes with --action config, and --action config needs --set")
		}
		for _, h := range hosts {
			if h = strings.TrimSpace(h); h != "" {
				r.Hosts = append(r.Hosts, h)
			}
		}
		if len(envs) > 0 {
			want := map[string]bool{}
			for _, e := range envs {
				want[strings.TrimSpace(e)] = true
			}
			as, err := cl().ListAgents(cmd.Context())
			if err != nil {
				return r, err
			}
			for _, a := range as {
				if want[string(a.Env)] {
					r.Hosts = append(r.Hosts, a.Hostname)
				}
			}
		}
		if len(r.Hosts) == 0 {
			return r, fmt.Errorf("give --hosts or --env")
		}
		return r, nil
	}
	flags := func(cmd *cobra.Command, withConfirm bool) {
		f := cmd.Flags()
		f.StringVar(&req.Program, "program", "", "program (required): mysql, mongodb, dba-agent, a tool or an exporter")
		f.StringVar(&req.Action, "action", "", "install | update | remove | stop | start | major | config (required)")
		f.StringArrayVar(&sets, "set", nil, "config: an option, name=value (repeat)")
		f.BoolVar(&req.Restart, "restart", false, "config: restart the engine when an option needs it")
		f.StringVar(&req.Version, "version", "", "version (default: the newest)")
		f.StringVar(&req.Repo, "repo", "", "repository")
		f.BoolVar(&req.AllowDowngrade, "allow-downgrade", false, "allow versions lower than the installed ones")
		f.StringSliceVar(&hosts, "hosts", nil, "servers, comma separated")
		f.StringSliceVar(&envs, "env", nil, "every server of these envs (dev,stg,prod)")
		f.StringVar(&req.When, "at", api.ChangeMaintenance, "now | maintenance (each server's own window)")
		f.IntVar(&req.MaxParallel, "max-parallel", 1, "servers at once")
		f.BoolVar(&req.ContinueOnFailure, "continue-on-failure", false, "keep going when a server fails")
		f.BoolVar(&req.NoEnvOrder, "no-env-order", false, "let envs overlap instead of dev, then stg, then prod")
		if withConfirm {
			f.StringVar(&req.Confirm, "confirm", "", "the envs that need a confirmation, as plan shows them (e.g. prod)")
		}
		_ = cmd.MarkFlagRequired("program")
		_ = cmd.MarkFlagRequired("action")
	}

	plan := &cobra.Command{
		Use:   "plan",
		Short: "Show the servers taking part, those left out, and what to confirm",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := request(cmd)
			if err != nil {
				return err
			}
			p, err := cl().PlanRollout(cmd.Context(), r)
			if err != nil || asJSON {
				return orJSON(p, err)
			}
			printRolloutPlan(p)
			return nil
		},
	}
	flags(plan, false)

	apply := &cobra.Command{
		Use:   "apply",
		Short: "Create the rollout",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := request(cmd)
			if err != nil {
				return err
			}
			ro, err := cl().CreateRollout(cmd.Context(), r)
			if err != nil || asJSON {
				return orJSON(ro, err)
			}
			fmt.Printf("created rollout %s: %s %s on %d server(s), %d left out\n",
				ro.ID, ro.Program, ro.Action, len(ro.Changes), len(ro.Excluded))
			return nil
		},
	}
	flags(apply, true)

	var active bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List rollouts, newest first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rs, err := cl().ListRollouts(cmd.Context(), active, 50)
			if err != nil || asJSON {
				return orJSON(rs, err)
			}
			w := table()
			fmt.Fprintln(w, "ID\tPROGRAM\tACTION\tSTATE\tSERVERS\tPROGRESS\tBY\tCREATED")
			for _, ro := range rs {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", ro.ID, ro.Program, ro.Action, ro.State,
					len(ro.Changes), rolloutProgress(ro), ro.CreatedBy, kst(&ro.CreatedAt))
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&active, "active", false, "only running rollouts")

	get := &cobra.Command{
		Use:   "get <id>",
		Short: "Show a rollout and its servers",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ro, err := cl().GetRollout(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(ro, err)
			}
			printRollout(ro)
			return nil
		},
	}
	cancel := &cobra.Command{
		Use:   "cancel <id>",
		Short: "Cancel the servers that have not finished",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ro, err := cl().CancelRollout(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(ro, err)
			}
			fmt.Printf("rollout %s: %s (%s)\n", ro.ID, ro.State, ro.Message)
			return nil
		},
	}
	c.AddCommand(plan, apply, list, get, cancel)
	return c
}

// rolloutProgress is "done/total" of a rollout's changes.
func rolloutProgress(ro api.Rollout) string {
	done := 0
	for _, c := range ro.Changes {
		if api.ChangeDone(c.State) {
			done++
		}
	}
	return fmt.Sprintf("%d/%d", done, len(ro.Changes))
}

func rolloutWhat(r api.RolloutRequest) string {
	s := r.Program + " " + r.Action
	if r.Version != "" {
		s += " " + r.Version
	}
	if r.Repo != "" {
		s += "@" + r.Repo
	}
	return s
}

func printRolloutPlan(p api.RolloutPlan) {
	order := "dev → stg → prod"
	if p.NoEnvOrder {
		order = "envs overlap"
	}
	onFail := "cancel the servers not started"
	if p.ContinueOnFailure {
		onFail = "continue"
	}
	fmt.Printf("%s, %s, %d at a time, %s, on failure: %s\n", rolloutWhat(p.RolloutRequest), p.When, p.MaxParallel, order, onFail)
	w := table()
	fmt.Fprintln(w, "HOST\tENV\tFROM\tTO\tSTEPS\tSTART\tNEEDS\tLEFT OUT")
	for _, t := range p.Targets {
		from, to := "", ""
		for _, s := range t.Steps {
			if s.Program == p.Program {
				from, to = s.From, s.To
			}
		}
		start := "-"
		if t.Excluded == "" {
			start = kst(&t.NotBefore)
			if to == "" && (p.Action == api.ActionInstall || p.Action == api.ActionUpdate) {
				to = "newest"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", t.Hostname, t.Env, from, to, len(t.Steps), start, t.MinRole, t.Excluded)
	}
	_ = w.Flush()
	fmt.Printf("%d server(s) take part, %d left out\n", p.Included, len(p.Targets)-p.Included)
	if p.ConfirmWith != "" {
		fmt.Printf("needs: --confirm %s\n", p.ConfirmWith)
	}
	for _, b := range p.Blocks {
		fmt.Printf("BLOCKED: %s\n", b)
	}
}

func printRollout(ro api.Rollout) {
	what := rolloutWhat(api.RolloutRequest{Program: ro.Program, Action: ro.Action, Version: ro.Version, Repo: ro.Repo})
	fmt.Printf("rollout %s: %s, %s (%s)\n", ro.ID, what, ro.State, rolloutProgress(ro))
	fmt.Printf("  by %s at %s, %s, %d at a time\n", ro.CreatedBy, kst(&ro.CreatedAt), ro.When, ro.MaxParallel)
	if ro.Message != "" {
		fmt.Printf("  %s\n", ro.Message)
	}
	w := table()
	fmt.Fprintln(w, "HOST\tENV\tCHANGE\tSTATE\tSTART\tMESSAGE")
	for _, c := range ro.Changes {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", c.Hostname, c.Env, c.ID, c.State, kst(&c.NotBefore), c.Message)
	}
	var out []string
	for h := range ro.Excluded {
		out = append(out, h)
	}
	sort.Strings(out)
	for _, h := range out {
		fmt.Fprintf(w, "%s\t\t\tleft out\t\t%s\n", h, ro.Excluded[h])
	}
	_ = w.Flush()
}
