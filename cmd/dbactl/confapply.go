package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// confApplyCmd creates a config_apply job (docs/config-apply.md).
func confApplyCmd() *cobra.Command {
	var engine, preset, confirm, notBefore string
	var set []string
	var restart, wait bool
	var names []string
	for n := range api.ConfigPresets {
		names = append(names, n)
	}
	sort.Strings(names)
	c := &cobra.Command{
		Use:   "apply <host> --engine mysql|postgresql|mongodb|mssql --set name=value ... | --preset <name>",
		Short: "Set options in the engine's configuration file and apply them to the running server",
		Long: `config_apply writes the options to the [mysqld] section of my.cnf (keeping the loose- form
the file already uses) and applies them with SET GLOBAL. An option that cannot change on a
running server needs --restart (and --confirm); without it nothing is changed. PostgreSQL
settings go to conf.d/zz-config-apply.conf and apply with pg_reload_conf(); a postmaster
setting (shared_buffers, max_connections) needs --restart. MongoDB keys are dotted mongod.conf
keys; setParameter.*, systemLog.verbosity and operationProfiling.slowOpThresholdMs apply on
the running mongod, other keys need --restart. SQL Server takes sp_configure options
("cost threshold for parallelism=30"); static ones ("user connections") need --restart, which
restarts the SQL Server service and SQL Server Agent with it. The change shows
in the file backup history with the job as its author (docs/config-apply.md).
Presets: ` + strings.Join(names, ", ") + `. Prod needs admin and --confirm.`,
		Example: `  dbactl conf apply db-stg-01 --preset mysql-audit
  dbactl conf apply db-prod-01 --engine mysql --set long_query_time=2 --confirm db-prod-01
  dbactl conf apply db-dev-01 --engine postgresql --set log_min_duration_statement=500
  dbactl conf apply db-dev-01 --engine mongodb --set operationProfiling.slowOpThresholdMs=250`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := api.ConfigApplyParams{Engine: engine, Set: map[string]string{}, Restart: restart}
			if preset != "" {
				pr, ok := api.ConfigPresets[preset]
				if !ok {
					return fmt.Errorf("unknown preset %q (%s)", preset, strings.Join(names, ", "))
				}
				p.Engine = pr.Engine
				for k, v := range pr.Set {
					p.Set[k] = v
				}
			}
			for _, kv := range set {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					return fmt.Errorf("--set %q: want name=value", kv)
				}
				p.Set[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
			if p.Engine == "" {
				return fmt.Errorf("--engine or --preset is required")
			}
			nb, err := parseWhen(notBefore)
			if err != nil {
				return err
			}
			raw, _ := json.Marshal(p)
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: args[0], Type: "config_apply",
				Params: raw, Confirm: confirm, NotBefore: nb})
			if err != nil {
				return err
			}
			if !wait {
				if asJSON {
					return printJSON(j)
				}
				fmt.Printf("created %s (config_apply on %s, %s)\n", j.ID, j.Hostname, j.State)
				return nil
			}
			return waitAndPrint(cmd.Context(), j.ID)
		},
	}
	c.Flags().StringVar(&engine, "engine", "", "mysql")
	c.Flags().StringArrayVar(&set, "set", nil, "name=value (repeat)")
	c.Flags().StringVar(&preset, "preset", "", "a named option set")
	c.Flags().BoolVar(&restart, "restart", false, "allow a restart for options that need one (needs --confirm)")
	c.Flags().StringVar(&confirm, "confirm", "", "repeat the hostname (prod, --restart)")
	c.Flags().StringVar(&notBefore, "not-before", "", "do not start before (RFC3339 or +30m)")
	c.Flags().BoolVar(&wait, "wait", false, "wait until the job finishes")
	return c
}
