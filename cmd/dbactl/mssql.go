package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- mssql (docs/windows-mssql.md) ----------

func mssqlCmd() *cobra.Command {
	c := &cobra.Command{Use: "mssql", Short: "SQL Server on Windows hosts (docs/windows-mssql.md)"}
	var instance, user, confirm string
	var wait bool
	adopt := &cobra.Command{
		Use:   "adopt <host>",
		Short: "Create the dba_agent login with an administrator login given once (env admin)",
		Long: `adopt asks for the password of an administrator login (sysadmin, default sa) and seals it to
the agent's job key: the controller stores only ciphertext and the agent uses it once to create or
reset dba_agent. Its password is generated on the server and escrowed (DESIGN 3.5.1). The instance
must accept SQL Server logins (mixed mode). The password is read from the terminal without echo,
or from the first line of standard input.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := args[0]
			as, err := cl().ListAgents(cmd.Context())
			if err != nil {
				return err
			}
			var ag *api.Agent
			for i := range as {
				if as[i].Hostname == host {
					ag = &as[i]
				}
			}
			if ag == nil {
				return fmt.Errorf("no agent %q", host)
			}
			if ag.Inventory == nil || ag.Inventory.JobKey == "" {
				return fmt.Errorf("%s has not reported a job key yet: update its agent or wait for its inventory", host)
			}
			pw, err := readPassword(fmt.Sprintf("password of %s on %s: ", user, host))
			if err != nil {
				return err
			}
			b, _ := json.Marshal(api.MSSQLAdminLogin{User: user, Password: pw})
			sealed, err := jobkey.Seal(ag.Inventory.JobKey, b)
			if err != nil {
				return err
			}
			params, _ := json.Marshal(api.MSSQLAdoptParams{Engine: api.EngineMSSQL, Instance: instance, Admin: sealed})
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: host, Type: "mssql_adopt", Params: params, Confirm: confirm})
			if err != nil {
				return err
			}
			if !wait {
				if asJSON {
					return printJSON(j)
				}
				fmt.Printf("created %s (%s on %s, %s)\n", j.ID, j.Type, j.Hostname, j.State)
				return nil
			}
			return waitAndPrint(cmd.Context(), j.ID)
		},
	}
	adopt.Flags().StringVar(&instance, "instance", "", "instance name when the host has several (MSSQLSERVER, SQLEXPRESS)")
	adopt.Flags().StringVar(&user, "user", "sa", "administrator login (a sysadmin)")
	adopt.Flags().StringVar(&confirm, "confirm", "", "repeat the hostname (prod)")
	adopt.Flags().BoolVar(&wait, "wait", false, "wait until the job finishes")
	c.AddCommand(adopt, mssqlPatchesCmd(), mssqlPatchCmd(), mssqlInstallCmd())
	return c
}

// mssqlPatchesCmd lists the SQL Server servers with their build and the patches that fit.
func mssqlPatchesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "patches [<host>]",
		Short: "SQL Server builds, the patches that fit them and pending restarts (docs/mssql-patch.md)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			as, err := cl().ListAgents(cmd.Context())
			if err != nil {
				return err
			}
			type row struct {
				Host    string           `json:"host"`
				Env     api.Env          `json:"env"`
				Build   string           `json:"build"`
				Branch  string           `json:"branch"`
				Level   string           `json:"update_level,omitempty"`
				Suggest *api.MSSQLPatch  `json:"suggest,omitempty"`
				Patches []api.MSSQLPatch `json:"patches,omitempty"`
				Reboot  bool             `json:"reboot_pending,omitempty"`
				Reasons []string         `json:"reboot_reasons,omitempty"`
			}
			var rows []row
			for _, a := range as {
				if len(args) == 1 && a.Hostname != args[0] || a.Inventory == nil {
					continue
				}
				for _, in := range a.Inventory.Instances {
					if in.Engine != api.EngineMSSQL {
						continue
					}
					rows = append(rows, row{Host: a.Hostname, Env: a.Env, Build: in.Build, Branch: in.Branch, Level: in.UpdateLevel,
						Suggest: api.BestMSSQLPatch(in.Patches, in.Build), Patches: in.Patches,
						Reboot: a.Inventory.RebootPending, Reasons: a.Inventory.RebootReasons})
				}
			}
			if asJSON {
				return printJSON(rows)
			}
			fmt.Printf("%-16s %-5s %-14s %-6s %-8s %-28s %s\n", "HOST", "ENV", "BUILD", "BRANCH", "LEVEL", "SUGGESTED", "RESTART")
			for _, r := range rows {
				sug := "-"
				if r.Suggest != nil {
					sug = r.Suggest.KB + " " + r.Suggest.Level
					if r.Suggest.Security() {
						sug += " (security)"
					}
					if r.Suggest.ChangesBranch(r.Build) {
						sug += " (branch)"
					}
				}
				rb := "-"
				if r.Reboot {
					rb = "pending: " + strings.Join(r.Reasons, ", ")
				}
				fmt.Printf("%-16s %-5s %-14s %-6s %-8s %-28s %s\n", r.Host, r.Env, orDash(r.Build), orDash(r.Branch), orDash(r.Level), sug, rb)
				if len(args) == 1 {
					for _, p := range r.Patches {
						fmt.Printf("  %-10s %-7s %-12s %-10s released %s\n", p.KB, p.Kind, p.Build, p.Level, p.Released)
					}
				}
			}
			return nil
		},
	}
}

func mssqlPatchCmd() *cobra.Command {
	var req api.MSSQLPatchRequest
	var confirm []string
	var planOnly, wait bool
	c := &cobra.Command{
		Use:   "patch <host>... --kb <KB> [--backup none|system|all] [--reboot notify|auto] [--allow-branch-change] [--at now|maintenance]",
		Short: "Apply a SQL Server CU or GDR from the repository (docs/mssql-patch.md)",
		Long: `Applies a patch of windows/mssql<year>-patch/ with Microsoft's installer: one mssql_patch job, after a
COPY_ONLY backup job with --backup system (master, model, msdb) or all. The installer stops and
starts SQL Server. A failed patch is not undone (remove it under Installed Updates, or restore).

  --reboot notify (default)  the job succeeds with "restart needed" and an alert when Windows needs one
  --reboot auto              the agent restarts Windows 60 seconds later and checks again (admin)
  --allow-branch-change      a CU on a server of the GDR branch, which cannot go back (admin)

Several hosts: every host is checked first and nothing starts if one fails; then the hosts go one
after the other in the order given, each waited for, and the rest are not started after a failure.

Roles: operator in dev and stg, admin in prod with --confirm <host> (a list for several). dbactl
mssql patches lists the patches that fit each server.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			reqs := make([]api.MSSQLPatchRequest, len(args))
			failed := false
			for i, host := range args {
				reqs[i] = req
				reqs[i].Hostname = host
				reqs[i].Confirm = ""
				if slices.Contains(confirm, host) {
					reqs[i].Confirm = host
				}
				pl, err := cl().MSSQLPatch(ctx, reqs[i], true)
				if err != nil {
					return fmt.Errorf("%s: %w", host, err)
				}
				if planOnly && asJSON && len(args) == 1 {
					return printJSON(pl)
				}
				if planOnly || !pl.OK {
					if len(args) > 1 {
						fmt.Printf("== %s\n", host)
					}
					printReplicaPlan(api.ReplicaPlan{Checks: pl.Checks, Role: pl.Role, Confirm: pl.Confirm})
				}
				failed = failed || !pl.OK
			}
			if failed {
				return errors.New("the patch would fail: fix the errors above")
			}
			if planOnly {
				return nil
			}
			for _, r := range reqs {
				pl, err := cl().MSSQLPatch(ctx, r, false)
				if err != nil {
					return fmt.Errorf("%s: %w", r.Hostname, err)
				}
				for _, j := range pl.Jobs {
					fmt.Printf("%s %-11s %s\n", j.ID, j.Type, j.Hostname)
				}
				if !wait && len(reqs) == 1 {
					return nil
				}
				if err := waitMSSQLPatch(ctx, r.Hostname, pl.Jobs); err != nil {
					return err
				}
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&req.KB, "kb", "", "the patch (KB number, from dbactl mssql patches)")
	f.StringVar(&req.BackupBefore, "backup", "none", "backup first: none, system (master, model, msdb) or all")
	f.StringVar(&req.Reboot, "reboot", "notify", "notify or auto")
	f.BoolVar(&req.AllowBranchChange, "allow-branch-change", false, "allow a CU on a GDR-branch server")
	f.StringVar(&req.At, "at", "now", "now or maintenance (the server's window)")
	f.StringSliceVar(&confirm, "confirm", nil, "the host names, required in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the jobs (always with several hosts)")
	_ = c.MarkFlagRequired("kb")
	return c
}

// waitMSSQLPatch waits for a host's backup and patch jobs and prints the build change.
func waitMSSQLPatch(ctx context.Context, host string, jobs []api.Job) error {
	for _, j := range jobs {
		d, err := cl().WaitJob(ctx, j.ID, 5*time.Second)
		if err != nil {
			return err
		}
		if d.Job.State != api.JobSucceeded {
			return fmt.Errorf("job %s (%s) on %s ended %s: %s", d.Job.ID, d.Job.Type, host, d.Job.State, d.Job.Message)
		}
		fmt.Printf("%s %s: %s\n", d.Job.ID, d.Job.Type, d.Job.State)
		if d.Job.Type != "mssql_patch" {
			continue
		}
		var r api.MSSQLPatchResult
		if json.Unmarshal(d.Job.Result, &r) != nil {
			continue
		}
		fmt.Printf("%s: %s -> %s", host, r.From, r.To)
		switch {
		case r.RebootRequired:
			fmt.Printf(", restart needed (%s)", strings.Join(r.RebootReasons, ", "))
		case r.Rebooted:
			fmt.Print(", Windows restarted")
		}
		fmt.Println()
		for _, w := range r.Warnings {
			fmt.Println("warning:", w)
		}
	}
	return nil
}

func mssqlInstallCmd() *cobra.Command {
	var req api.MSSQLInstallRequest
	var planOnly, wait bool
	c := &cobra.Command{
		Use:   "install <host> --edition standard|developer [--major 2022] [--build] [--instance] [--root] [--port] [--patch cu|gdr|none]",
		Short: "Install SQL Server 2019 or 2022 from the repository's media (docs/mssql-install.md)",
		Long: `Installs SQL Server on a Windows server that has none: the ISO of windows/mssql<year>/ (LATEST by
default) with the newest patch of the branch slipstreamed (--patch cu, gdr or none), set up to the
company standard: data under --root (D:\MSSQL), mixed mode, a fixed TCP port, Korean_Wansung_CI_AS.
The agent then makes dba_agent (escrowed, no adopt needed) and disables sa; the sa password is kept
nowhere. A failed install is not undone.

Roles: operator in dev and stg, admin in prod with --confirm <host>.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			req.Hostname = args[0]
			pl, err := cl().MSSQLInstall(ctx, req, true)
			if err != nil {
				return err
			}
			if planOnly && asJSON {
				return printJSON(pl)
			}
			if planOnly || !pl.OK {
				printReplicaPlan(api.ReplicaPlan{Checks: pl.Checks, Role: pl.Role, Confirm: pl.Confirm})
				if !pl.OK {
					return errors.New("the install would fail: fix the errors above")
				}
				return nil
			}
			if pl, err = cl().MSSQLInstall(ctx, req, false); err != nil {
				return err
			}
			fmt.Printf("%s %s %s\n", pl.Job.ID, pl.Job.Type, pl.Job.Hostname)
			if !wait {
				return nil
			}
			d, err := cl().WaitJob(ctx, pl.Job.ID, 10*time.Second)
			if err != nil {
				return err
			}
			var r api.MSSQLInstallResult
			_ = json.Unmarshal(d.Job.Result, &r)
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			fmt.Printf("%s: SQL Server %s %s (%s, TCP %d), %s escrowed, sa disabled %v", req.Hostname, r.Edition, r.Version, r.Instance, r.Port, r.Login, r.SADisabled)
			if r.RebootRequired {
				fmt.Printf(", restart needed (%s)", strings.Join(r.RebootReasons, ", "))
			}
			fmt.Println()
			for _, w := range r.Warnings {
				fmt.Println("warning:", w)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&req.Edition, "edition", "", "standard or developer")
	f.IntVar(&req.Major, "major", 2022, "2019 or 2022")
	f.StringVar(&req.Build, "build", "", "the media build (default: the repository's LATEST)")
	f.StringVar(&req.Instance, "instance", "MSSQLSERVER", "MSSQLSERVER or a name")
	f.StringVar(&req.Root, "root", api.DefaultMSSQLRoot, "the data folder")
	f.IntVar(&req.Port, "port", api.DefaultMSSQLPort, "the fixed TCP port")
	f.StringVar(&req.Collation, "collation", api.DefaultMSSQLCollation, "the server collation")
	f.IntVar(&req.MaxMemoryMB, "max-memory-mb", 0, "max server memory (default: all but max(4 GB, 10%))")
	f.StringVar(&req.Patch, "patch", api.InstallPatchCU, "slipstream the newest patch of the cu or gdr branch, or none")
	f.StringVar(&req.PatchKB, "kb", "", "a particular patch to slipstream")
	f.BoolVar(&req.Firewall, "firewall", false, "add an inbound firewall rule for the port")
	f.StringVar(&req.Confirm, "confirm", "", "the host name, required in prod")
	f.BoolVar(&planOnly, "plan", false, "only print the controller's checks")
	f.BoolVar(&wait, "wait", false, "wait for the job")
	_ = c.MarkFlagRequired("edition")
	return c
}

// readPassword reads a secret from the terminal without echo, or the first line of a pipe.
func readPassword(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if s := strings.TrimRight(string(b), "\r\n"); s != "" {
			return s, nil
		}
		return "", errors.New("empty password")
	}
	v, err := readKey(os.Stdin)
	if err != nil {
		return "", errors.New("no password on standard input")
	}
	return v, nil
}
