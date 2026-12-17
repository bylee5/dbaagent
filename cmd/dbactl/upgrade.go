package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// upgradeCmd is the major upgrade's check and the MongoDB featureCompatibilityVersion
// (docs/major-upgrade.md). The upgrade itself is a change: --item mysql:major@mysql97.
func upgradeCmd() *cobra.Command {
	c := &cobra.Command{Use: "upgrade", Short: "Major upgrades: check one, raise MongoDB's featureCompatibilityVersion",
		Long: `The upgrade itself is a change step:
  dbactl change apply --host db-stg-01 --at maintenance --item mysql:major@mysql97

check runs the same checks on the server and changes nothing (upgrade_check).
fcv raises MongoDB's featureCompatibilityVersion to the running major (mongodb_fcv); after it
the previous major no longer reads the data.`}

	var host, program, repo, version string
	check := &cobra.Command{
		Use:   "check",
		Short: "Check a major upgrade on a server without changing it",
		Example: `  dbactl upgrade check --host db-stg-01 --program mysql --repo mysql97
  dbactl upgrade check --host db-dev-01 --program mongosh --repo mongosh3`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, _ := json.Marshal(api.MajorParams{Program: program, Repo: repo, Version: version})
			na := time.Now().Add(30 * time.Minute)
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: host, Type: "upgrade_check", Params: params, NotAfter: &na})
			if err != nil {
				return err
			}
			d, err := cl().WaitJob(cmd.Context(), j.ID, 2*time.Second)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(d)
			}
			if d.Job.State != api.JobSucceeded {
				printDetail(d)
				return fmt.Errorf("job %s ended %s", d.Job.ID, d.Job.State)
			}
			var r api.MajorResult
			if err := json.Unmarshal(d.Job.Result, &r); err != nil {
				return fmt.Errorf("result of %s: %w", d.Job.ID, err)
			}
			return printFindings(r)
		},
	}
	check.Flags().StringVar(&host, "host", "", "server (required)")
	check.Flags().StringVar(&program, "program", "", "mysql, mongodb, a tool or an exporter (required)")
	check.Flags().StringVar(&repo, "repo", "", "target repository, e.g. mysql97, mongodb90, mongosh3 (required)")
	check.Flags().StringVar(&version, "version", "", "target version in the repository (default: its newest)")
	for _, f := range []string{"host", "program", "repo"} {
		_ = check.MarkFlagRequired(f)
	}

	var fhost, fversion, confirm string
	fcv := &cobra.Command{
		Use:   "fcv",
		Short: "Raise MongoDB's featureCompatibilityVersion to the running major",
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, _ := json.Marshal(api.FCVParams{Version: fversion})
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: fhost, Type: "mongodb_fcv", Params: params, Confirm: confirm})
			if err != nil {
				return err
			}
			return waitAndPrint(cmd.Context(), j.ID)
		},
	}
	fcv.Flags().StringVar(&fhost, "host", "", "server (required)")
	fcv.Flags().StringVar(&fversion, "version", "", "the running major.minor, e.g. 9.0 (default: the running one)")
	fcv.Flags().StringVar(&confirm, "confirm", "", "repeat the host name (required)")
	_ = fcv.MarkFlagRequired("host")

	c.AddCommand(check, fcv)
	return c
}

var findingLabel = map[string]string{api.FindingBlock: "BLOCK", api.FindingWarn: "WARN", api.FindingOK: "ok"}

func printFindings(r api.MajorResult) error {
	to := r.To
	if to == "" {
		to = "?"
	}
	fmt.Printf("%s %s (%s) → %s (%s)\n", r.Package, r.From, r.FromRepo, to, r.ToRepo)
	w := table()
	fmt.Fprintln(w, "RESULT\tCHECK\tMESSAGE")
	for _, f := range r.Findings {
		fmt.Fprintf(w, "%s\t%s\t%s\n", findingLabel[f.Level], f.Code, strings.ReplaceAll(f.Message, "\n", " / "))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if !r.OK {
		return fmt.Errorf("the upgrade is blocked: fix the BLOCK lines first")
	}
	fmt.Println("the upgrade may go ahead")
	return nil
}
