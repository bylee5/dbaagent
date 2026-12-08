package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

func pkgCmd() *cobra.Command {
	c := &cobra.Command{Use: "pkg", Short: "Packages in the rpmbuilder repositories (DESIGN 6)"}

	var host, repo, name string
	versions := &cobra.Command{
		Use:   "versions --host <host> --repo <repo-id>",
		Short: "List the builds of a package as the host sees its repository",
		Long: `Runs a read-only pkg_versions job on the host: the repository is queried from a
private repository directory, so nothing on the host changes and any major can be listed.
For MySQL and MongoDB, BACKUP shows whether a backup tool for that build is in the
repository (D15); a build without one cannot be installed.`,
		Example: "  dbactl pkg versions --host db-prod-01 --repo mysql84\n  dbactl pkg versions --host db-prod-01 --repo mysqlsh",
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, _ := json.Marshal(api.PkgVersionsParams{Repo: repo, Name: name})
			na := time.Now().Add(10 * time.Minute)
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{
				Hostname: host, Type: "pkg_versions", Params: params, NotAfter: &na})
			if err != nil {
				return err
			}
			d, err := cl().WaitJob(cmd.Context(), j.ID, time.Second)
			if err != nil {
				return err
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			var res api.PkgVersionsResult
			if err := json.Unmarshal(d.Job.Result, &res); err != nil {
				return err
			}
			if asJSON {
				return printJSON(res)
			}
			fmt.Printf("%s from %s on %s", res.Name, res.Repo, host)
			if res.Installed != "" {
				fmt.Printf(" (installed %s)", res.Installed)
			}
			fmt.Println()
			w := table()
			backup := len(res.Versions) > 0 && res.Versions[0].Backup != nil
			if backup {
				fmt.Fprintln(w, "VERSION\tARCH\t\tBACKUP")
			} else {
				fmt.Fprintln(w, "VERSION\tARCH\t")
			}
			for _, v := range res.Versions {
				mark := ""
				if v.EVR == res.Installed {
					mark = "installed"
				}
				line := fmt.Sprintf("%s\t%s\t%s", v.EVR, v.Arch, mark)
				if b := v.Backup; b != nil {
					if b.OK {
						line += "\tok (" + b.Tool + ")"
					} else {
						line += "\tBLOCKED: " + b.Reason
					}
				}
				fmt.Fprintln(w, line)
			}
			if len(res.Versions) == 0 {
				fmt.Fprintln(w, "(no builds)")
			}
			return w.Flush()
		},
	}
	versions.Flags().StringVar(&host, "host", "", "host whose view of the repository to use (required)")
	versions.Flags().StringVar(&repo, "repo", "", "repository ID, e.g. mysql84, mysqlsh, node-exporter1 (required)")
	versions.Flags().StringVar(&name, "name", "", "package name (default: the repository's main package)")
	_ = versions.MarkFlagRequired("host")
	_ = versions.MarkFlagRequired("repo")
	c.AddCommand(versions)
	return c
}

func compatCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "compat",
		Short: "Backup tool compatibility rules (D15): which tool build a server version needs",
		Long: `A server build is installed only if its backup tool is in the repository (D15).
A rule maps a server package and version series to a tool repository and package, with the
oldest usable tool version; without --min-tool the tool must be at least the server's x.y.z.
The longest matching series wins; "*" matches every version. MySQL and MongoDB builds
without a matching rule are refused.`,
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List the rules",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rs, err := cl().ListCompat(cmd.Context())
			if err != nil || asJSON {
				return orJSON(rs, err)
			}
			w := table()
			fmt.Fprintln(w, "SERVER\tSERIES\tTOOL REPO\tTOOL\tMIN TOOL\tNOTE\tUPDATED BY\tUPDATED")
			for _, r := range rs {
				min := r.MinToolVersion
				if min == "" {
					min = "= server"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ServerPackage, r.Series, r.ToolRepo, r.ToolPackage,
					min, r.Note, r.UpdatedBy, ts(&r.UpdatedAt))
			}
			return w.Flush()
		},
	}
	var r api.CompatRule
	set := &cobra.Command{
		Use:     "set <server-package> <series|*>",
		Short:   "Add or replace a rule (admin in every env)",
		Args:    cobra.ExactArgs(2),
		Example: "  dbactl compat set mongodb 9.0 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.14.0 --note \"tools 100.14 supports 9.0\"",
		RunE: func(cmd *cobra.Command, a []string) error {
			r.ServerPackage, r.Series = a[0], a[1]
			if r.ToolRepo == "" || r.ToolPackage == "" {
				return errors.New("--tool-repo and --tool are required")
			}
			got, err := cl().PutCompat(cmd.Context(), r)
			if err != nil || asJSON {
				return orJSON(got, err)
			}
			fmt.Printf("%s %s -> %s from %s\n", got.ServerPackage, got.Series, got.ToolPackage, got.ToolRepo)
			return nil
		},
	}
	set.Flags().StringVar(&r.ToolRepo, "tool-repo", "", "tool repository ID (required)")
	set.Flags().StringVar(&r.ToolPackage, "tool", "", "tool package name (required)")
	set.Flags().StringVar(&r.MinToolVersion, "min-tool", "", "oldest usable tool version (default: the server's x.y.z)")
	set.Flags().StringVar(&r.Note, "note", "", "why (release notes, test)")
	del := &cobra.Command{
		Use:   "delete <server-package> <series|*>",
		Short: "Remove a rule (admin in every env); matching builds become uninstallable",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, a []string) error {
			if err := cl().DeleteCompat(cmd.Context(), a[0], a[1]); err != nil {
				return err
			}
			fmt.Printf("deleted %s %s\n", a[0], a[1])
			return nil
		},
	}
	c.AddCommand(list, set, del)
	return c
}
