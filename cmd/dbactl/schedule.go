package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

func scheduleCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "schedule",
		Short: "Recurring or one-time jobs on several hosts (rollouts)",
		Long: `A schedule creates one job per target host at each run. max_parallel limits how many
run at once; with halt-on-failure (default) the first failed job cancels the rest of the run.

Examples:
  dbactl schedule create stg-update --type update --env stg --params '{"version":"8.4.8"}' \
      --at 2026-12-10T02:00:00+09:00 --max-parallel 1
  dbactl schedule create weekly-restore-test --type restore_test --env stg --host db-stg-restore \
      --params '{"engine":"mysql","source_host":"db-stg-01"}' --cron "0 4 * * 0" --window 2h
    (each run restores the newest backup of db-stg-01 onto the test server db-stg-restore)`,
	}

	var typ, env, params, cronExpr, at, tz, misfire, confirm string
	var hosts []string
	var maxParallel int
	var window time.Duration
	var noHalt bool
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a schedule (--cron or --at)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runAt, err := parseWhen(at)
			if err != nil {
				return err
			}
			req := api.CreateScheduleRequest{
				Name: args[0], Cron: cronExpr, RunAt: runAt, TZ: tz, JobType: typ,
				Target:      api.Target{Env: api.Env(env), Hosts: hosts},
				MaxParallel: maxParallel, Window: window, NoHalt: noHalt, Misfire: misfire, Confirm: confirm,
			}
			if params != "" {
				if !json.Valid([]byte(params)) {
					return errors.New("--params must be valid JSON")
				}
				req.Params = json.RawMessage(params)
			}
			sc, err := cl().CreateSchedule(cmd.Context(), req)
			if err != nil || asJSON {
				return orJSON(sc, err)
			}
			fmt.Printf("created schedule %s (%s); next run %s\n", sc.Name, sc.ID, ts(sc.NextRunAt))
			return nil
		},
	}
	f := create.Flags()
	f.StringVar(&typ, "type", "", "job type (required); restore and major_upgrade cannot be scheduled")
	f.StringVar(&env, "env", "", "target env: prod | stg | dev (required)")
	f.StringSliceVar(&hosts, "host", nil, "target host (repeatable); default every agent in --env")
	f.StringVar(&params, "params", "", "job parameters as JSON")
	f.StringVar(&cronExpr, "cron", "", `cron expression in --tz, e.g. "0 3 * * *" (optional leading seconds field)`)
	f.StringVar(&at, "at", "", "run once at (RFC3339 or +30m)")
	f.StringVar(&tz, "tz", "Asia/Seoul", "time zone of --cron")
	f.IntVar(&maxParallel, "max-parallel", 1, "jobs of one run active at the same time")
	f.DurationVar(&window, "window", 4*time.Hour, "jobs of a run must start within this after the run time")
	f.BoolVar(&noHalt, "no-halt", false, "keep going when a job of the run fails")
	f.StringVar(&misfire, "misfire", "skip", "a run missed by more than --window: skip | run_once")
	f.StringVar(&confirm, "confirm", "", "repeat the schedule name to confirm a dangerous job type in the env")
	_ = create.MarkFlagRequired("type")
	_ = create.MarkFlagRequired("env")

	list := &cobra.Command{
		Use:   "list",
		Short: "List schedules you can see",
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := cl().ListSchedules(cmd.Context())
			if err != nil || asJSON {
				return orJSON(l, err)
			}
			w := table()
			fmt.Fprintln(w, "NAME\tENV\tTYPE\tWHEN\tTARGET\tPARALLEL\tENABLED\tNEXT RUN\tLAST RUN")
			for _, sc := range l {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%v\t%s\t%s\n", sc.Name, sc.Target.Env, sc.JobType, when(sc),
					target(sc.Target), sc.MaxParallel, sc.Enabled, ts(sc.NextRunAt), ts(sc.LastRunAt))
			}
			return w.Flush()
		},
	}

	get := &cobra.Command{
		Use:   "get <name>",
		Short: "Show a schedule and its recent runs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := cl().GetSchedule(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(d, err)
			}
			sc := d.Schedule
			fmt.Printf("name:        %s (%s)\n", sc.Name, sc.ID)
			fmt.Printf("job:         %s %s\n", sc.JobType, string(sc.Params))
			fmt.Printf("target:      %s %s\n", sc.Target.Env, target(sc.Target))
			fmt.Printf("when:        %s\n", when(sc))
			fmt.Printf("parallel:    %d, window %s, halt on failure %v, misfire %s\n", sc.MaxParallel, sc.Window, sc.HaltOnFailure, sc.Misfire)
			fmt.Printf("enabled:     %v, next %s, last %s\n", sc.Enabled, ts(sc.NextRunAt), ts(sc.LastRunAt))
			fmt.Printf("created by:  %s at %s\n\nruns:\n", sc.CreatedBy, ts(&sc.CreatedAt))
			w := table()
			fmt.Fprintln(w, "  RUN\tRUN AT\tSTATUS\tJOBS\tSTATES\tMESSAGE")
			for _, r := range d.Runs {
				fmt.Fprintf(w, "  %s\t%s\t%s\t%d\t%s\t%s\n", r.ID, ts(&r.RunAt), r.Status, r.Jobs, states(r.JobStates), r.Message)
			}
			return w.Flush()
		},
	}

	toggle := func(enable bool) *cobra.Command {
		verb := "disable"
		if enable {
			verb = "enable"
		}
		return &cobra.Command{
			Use:   verb + " <name>",
			Short: strings.ToUpper(verb[:1]) + verb[1:] + " a schedule",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				sc, err := cl().SetScheduleEnabled(cmd.Context(), args[0], enable)
				if err != nil || asJSON {
					return orJSON(sc, err)
				}
				fmt.Printf("%s: enabled=%v, next run %s\n", sc.Name, sc.Enabled, ts(sc.NextRunAt))
				return nil
			},
		}
	}
	c.AddCommand(create, list, get, toggle(true), toggle(false))
	return c
}

func when(sc api.Schedule) string {
	if sc.Kind == api.ScheduleOnce {
		return "once " + ts(sc.RunAt)
	}
	return fmt.Sprintf("cron %q %s", sc.Cron, sc.TZ)
}

func target(t api.Target) string {
	if len(t.Hosts) == 0 {
		return "all"
	}
	return strings.Join(t.Hosts, ",")
}

func states(m map[api.JobState]int) string {
	var parts []string
	for s, n := range m {
		parts = append(parts, fmt.Sprintf("%s=%d", s, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}
