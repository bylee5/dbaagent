package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// credentialCmd is password rotation (docs/credential-rotate.md 6).
func credentialCmd() *cobra.Command {
	c := &cobra.Command{Use: "credential", Short: "DB account passwords the agent made: rotate them, see when they changed"}

	status := &cobra.Command{
		Use:   "status [<host>]",
		Short: "Accounts, their escrow version and when they last changed (never the values)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := ""
			if len(args) == 1 {
				host = args[0]
			}
			l, err := cl().ListCredentials(cmd.Context(), host)
			if err != nil || asJSON {
				return orJSON(l, err)
			}
			w := table()
			fmt.Fprintln(w, "HOST\tENV\tENGINE\tACCOUNT\tVERSION\tCHANGED\tBY\tDUE")
			for _, s := range l {
				due := "-"
				if s.DueAt != nil {
					due = ts(s.DueAt)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", s.Hostname, s.Env, s.Engine, s.Account, s.Version, ts(&s.ChangedAt), s.ChangedBy, due)
			}
			return w.Flush()
		},
	}

	rotate := credentialJobCmd("rotate <host>", "credential_rotate",
		"Give the agent's DB accounts new passwords: escrow, database, local files, exporter (prod: admin and --confirm)",
		`  dbactl credential rotate db-dev-01 --engine mongodb
  dbactl credential rotate db-prod-01 --engine mysql --account exporter --confirm db-prod-01`,
		"mysql | mongodb | mssql | postgresql (required)")
	reset := credentialJobCmd("reset <host>", "credential_reset",
		"Last resort when the escrow is wrong or lost: new passwords without the old ones (restarts MySQL and MongoDB; admin and --confirm)",
		`  dbactl credential reset db-dev-01 --engine mysql --confirm db-dev-01`,
		"mysql | mongodb | postgresql (required)")
	reset.Long = `Try "dbactl secret restore" first: it needs no restart. credential_reset restarts MySQL with
--skip-grant-tables --skip-networking (MongoDB: standalone on 127.0.0.1 without authentication),
sets new passwords, escrows them and writes the local files (docs/credential-reset.md 3).
PostgreSQL changes them over peer authentication without a restart. MSSQL is not supported.`
	c.AddCommand(status, rotate, reset)
	return c
}

// credentialJobCmd creates a job that takes api.CredentialRotateParams: credential_rotate,
// credential_reset and secret_restore.
func credentialJobCmd(use, jobType, short, example, engineHelp string) *cobra.Command {
	var engine, accounts, confirm, notBefore string
	var wait bool
	c := &cobra.Command{
		Use:     use,
		Short:   short,
		Example: example,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := api.CredentialRotateParams{Engine: engine}
			for _, a := range strings.Split(accounts, ",") {
				if a = strings.TrimSpace(a); a != "" {
					p.Accounts = append(p.Accounts, a)
				}
			}
			nb, err := parseWhen(notBefore)
			if err != nil {
				return err
			}
			raw, _ := json.Marshal(p)
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: args[0], Type: jobType,
				Params: raw, Confirm: confirm, NotBefore: nb})
			if err != nil {
				return err
			}
			if !wait {
				if asJSON {
					return printJSON(j)
				}
				fmt.Printf("created %s (%s %s on %s, %s)\n", j.ID, jobType, engine, j.Hostname, j.State)
				return nil
			}
			return waitAndPrint(cmd.Context(), j.ID)
		},
	}
	c.Flags().StringVar(&engine, "engine", "", engineHelp)
	c.Flags().StringVar(&accounts, "account", "", "comma-separated accounts (default: every account of the engine)")
	c.Flags().StringVar(&confirm, "confirm", "", "repeat the hostname")
	c.Flags().StringVar(&notBefore, "not-before", "", "do not start before (RFC3339 or +30m)")
	c.Flags().BoolVar(&wait, "wait", false, "wait until the job finishes")
	_ = c.MarkFlagRequired("engine")
	return c
}
