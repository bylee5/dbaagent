// Command dbactl is the operator CLI. It runs on the management server only and talks to
// dba-controller over a local unix socket; the caller is identified by OS user (DESIGN 3.3).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/opclient"
)

var (
	socketPath string
	asJSON     bool
)

func main() {
	root := &cobra.Command{
		Use:           "dbactl",
		Short:         "Operate dba-controller",
		Version:       buildinfo.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&socketPath, "socket", "/run/dba-controller/api.sock", "controller operator socket")
	root.PersistentFlags().BoolVar(&asJSON, "json", false, "print JSON")
	root.AddCommand(whoamiCmd(), agentCmd(), jobCmd(), scheduleCmd(), changeCmd(), upgradeCmd(), rolloutCmd(), datadogCmd(), recommendCmd(), autoUpgradeCmd(), secretCmd(), vaultCmd(), roleCmd(), pkgCmd(), compatCmd(), backupCmd(), storageCmd(), restoreCmd(), configCmd(), webCmd(), auditCmd(), alertCmd(), diagCmd(), logCmd(), mssqlCmd(), credentialCmd(), maskCmd(), replicaCmd())
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		var e *opclient.Error
		if errors.As(err, &e) && e.Status == 428 {
			os.Exit(3) // confirmation required
		}
		os.Exit(1)
	}
}

func cl() *opclient.Client { return opclient.New(socketPath) }

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func table() *tabwriter.Writer { return tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0) }

func ts(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// parseWhen accepts RFC3339 or a relative "+10m" / "+2h".
func parseWhen(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "+") {
		d, err := time.ParseDuration(s[1:])
		if err != nil {
			return nil, err
		}
		t := time.Now().Add(d)
		return &t, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("time must be RFC3339 (2026-12-09T03:00:00+09:00) or +duration (+30m): %w", err)
	}
	return &t, nil
}

func whoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show your OS user and roles as the controller sees them",
		RunE: func(cmd *cobra.Command, _ []string) error {
			w, err := cl().WhoAmI(cmd.Context())
			if err != nil || asJSON {
				return orJSON(w, err)
			}
			fmt.Println("user:", w.User)
			for _, r := range w.Roles {
				fmt.Printf("  %-5s %s\n", r.Env, r.Role)
			}
			return nil
		},
	}
}

func orJSON(v any, err error) error {
	if err != nil {
		return err
	}
	return printJSON(v)
}

// ---------- agent ----------

func agentCmd() *cobra.Command {
	c := &cobra.Command{Use: "agent", Short: "Agents and enrollment tokens"}

	var host, env string
	var ttl time.Duration
	token := &cobra.Command{
		Use:   "token",
		Short: "Create a one-time bootstrap token for a host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := cl().CreateToken(cmd.Context(), api.CreateTokenRequest{Hostname: host, Env: api.Env(env), TTL: ttl})
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			url := r.ControllerURL
			if url == "" {
				url = "https://<controller>:8443"
			}
			fmt.Printf("token expires at %s. Put this in /etc/dba-agent/agent.yaml on %s:\n\n", ts(&r.ExpiresAt), host)
			fmt.Printf("controller_url: %s\nenv: %s\nhostname: %s\nca_fingerprint: %s\nbootstrap_token: %s\n", url, env, host, r.CAFingerprint, r.Token)
			return nil
		},
	}
	token.Flags().StringVar(&host, "host", "", "hostname of the DB server (required)")
	token.Flags().StringVar(&env, "env", "", "prod | stg | dev (required)")
	token.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "token lifetime (max 168h)")
	_ = token.MarkFlagRequired("host")
	_ = token.MarkFlagRequired("env")

	list := &cobra.Command{
		Use:   "list",
		Short: "List agents you can see",
		RunE: func(cmd *cobra.Command, _ []string) error {
			as, err := cl().ListAgents(cmd.Context())
			if err != nil || asJSON {
				return orJSON(as, err)
			}
			w := table()
			fmt.Fprintln(w, "HOST\tENV\tSTATUS\tID\tVERSION\tOS\tLAST SEEN\tCERT EXPIRES")
			for _, a := range as {
				status := "online"
				if a.OfflineSince != nil {
					status = "OFFLINE since " + ts(a.OfflineSince)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s/%s\t%s\t%s\n", a.Hostname, a.Env, status, a.ID, a.AgentVersion, a.OS, a.Arch,
					ts(&a.LastSeen), ts(&a.CertNotAfter))
			}
			return w.Flush()
		},
	}
	get := &cobra.Command{
		Use:   "get <host>",
		Short: "Show an agent and its inventory (packages, exporters)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			as, err := cl().ListAgents(cmd.Context())
			if err != nil {
				return err
			}
			for _, a := range as {
				if a.Hostname != args[0] {
					continue
				}
				if asJSON {
					return printJSON(a)
				}
				printAgent(a)
				return nil
			}
			return fmt.Errorf("no agent %q that you can see", args[0])
		},
	}
	maint := &cobra.Command{
		Use:   "maintenance <host> [[days] HH:MM-HH:MM]",
		Short: "Show a server's maintenance (window, automatic upgrade, pending), or set its window (Asia/Seoul); \"default\" restores the default",
		Example: `  dbactl agent maintenance db-stg-01
  dbactl agent maintenance db-stg-01 02:00-05:00
  dbactl agent maintenance db-stg-01 sat 03:00-06:00
  dbactl agent maintenance db-stg-01 mon,thu 02:00-04:00
  dbactl agent maintenance db-stg-01 default`,
		Args: cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				mi, err := cl().Maintenance(cmd.Context(), args[0])
				if err != nil || asJSON {
					return orJSON(mi, err)
				}
				printMaintenance(mi)
				return nil
			}
			win := strings.Join(args[1:], " ")
			if win == "default" {
				win = ""
			}
			r, err := cl().SetMaintenance(cmd.Context(), args[0], win)
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			fmt.Printf("%s: maintenance window %s\n", r["hostname"], r["window"])
			return nil
		},
	}
	c.AddCommand(token, list, get, maint)
	return c
}

func printAgent(a api.Agent) {
	status := "online"
	if a.OfflineSince != nil {
		status = "OFFLINE since " + ts(a.OfflineSince)
	}
	fmt.Printf("host:         %s (%s)\nid:           %s\nstatus:       %s, last seen %s\n", a.Hostname, a.Env, a.ID, status, ts(&a.LastSeen))
	fmt.Printf("agent:        %s %s/%s\ncertificate:  expires %s\n", a.AgentVersion, a.OS, a.Arch, ts(&a.CertNotAfter))
	if a.Address != "" {
		fmt.Printf("address:      %s (heartbeat source; Prometheus scrapes it)\n", a.Address)
	}
	inv := a.Inventory
	if inv == nil {
		fmt.Println("inventory:    (not reported yet)")
		return
	}
	fmt.Printf("inventory:    reported %s\nos:           %s (kernel %s)\n", ts(a.InventoryAt), inv.OSRelease, inv.Kernel)
	if inv.MetricsPort > 0 {
		fmt.Printf("metrics:      :%d/metrics\n", inv.MetricsPort)
	} else {
		fmt.Println("metrics:      disabled")
	}
	w := table()
	fmt.Fprintln(w, "\nPACKAGE\tVERSION\tARCH")
	for _, p := range inv.Packages {
		fmt.Fprintf(w, "%s\t%s\t%s\n", p.Name, p.EVR, p.Arch)
	}
	if len(inv.Exporters) > 0 {
		fmt.Fprintln(w, "\nEXPORTER\tVERSION\tPORT\tSTATE")
		for _, x := range inv.Exporters {
			st := "inactive"
			if x.Active {
				st = "active"
			}
			if !x.Enabled {
				st += ", not enabled"
			}
			if x.Stopped {
				st = "stopped on purpose (dbactl change ... :start)"
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", x.Name, x.EVR, x.Port, st)
		}
	}
	if len(inv.Instances) > 0 {
		fmt.Fprintln(w, "\nENGINE\tVERSION\tPORT\tDATADIR\tSTATE\tMANAGED\tBINLOG")
		for _, in := range inv.Instances {
			st := "down"
			switch {
			case in.Stopped:
				st = "stopped on purpose"
			case in.Active:
				st = "running"
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", in.Engine, in.Version, in.Port, in.Datadir, st, yesNo(in.Managed), yesNo(in.Binlog))
		}
	}
	_ = w.Flush()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// ---------- job ----------

func jobCmd() *cobra.Command {
	c := &cobra.Command{Use: "job", Short: "Create and inspect jobs"}

	var host, typ, params, notBefore, notAfter, confirm string
	var wait bool
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a job (optionally scheduled with --not-before)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			nb, err := parseWhen(notBefore)
			if err != nil {
				return err
			}
			na, err := parseWhen(notAfter)
			if err != nil {
				return err
			}
			req := api.CreateJobRequest{Hostname: host, Type: typ, NotBefore: nb, NotAfter: na, Confirm: confirm}
			if params != "" {
				if !json.Valid([]byte(params)) {
					return errors.New("--params must be valid JSON")
				}
				req.Params = json.RawMessage(params)
			}
			j, err := cl().CreateJob(cmd.Context(), req)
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
	create.Flags().StringVar(&host, "host", "", "target hostname (required)")
	create.Flags().StringVar(&typ, "type", "", "job type, e.g. noop, install, update, backup, restore (required)")
	create.Flags().StringVar(&params, "params", "", "job parameters as JSON")
	create.Flags().StringVar(&notBefore, "not-before", "", "do not start before (RFC3339 or +30m)")
	create.Flags().StringVar(&notAfter, "not-after", "", "expire if not started by (RFC3339 or +2h)")
	create.Flags().StringVar(&confirm, "confirm", "", "repeat the hostname to confirm a dangerous job")
	create.Flags().BoolVar(&wait, "wait", false, "wait until the job finishes")
	_ = create.MarkFlagRequired("host")
	_ = create.MarkFlagRequired("type")

	var lhost, lstate, lrun string
	var limit int
	list := &cobra.Command{
		Use:   "list",
		Short: "List recent jobs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			js, err := cl().ListJobs(cmd.Context(), opclient.JobQuery{
				Host: lhost, State: api.JobState(strings.ToUpper(lstate)), Run: lrun, Limit: limit})
			if err != nil || asJSON {
				return orJSON(js, err)
			}
			w := table()
			fmt.Fprintln(w, "ID\tTYPE\tHOST\tENV\tSTATE\tCREATED BY\tCREATED\tNOT BEFORE")
			for _, j := range js {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.Type, j.Hostname, j.Env, j.State, j.CreatedBy, ts(&j.CreatedAt), ts(j.NotBefore))
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&lhost, "host", "", "only this host")
	list.Flags().StringVar(&lstate, "state", "", "only this state")
	list.Flags().StringVar(&lrun, "run", "", "only jobs of this schedule run")
	list.Flags().IntVar(&limit, "limit", 50, "maximum rows")

	get := &cobra.Command{
		Use:   "get <job-id>",
		Short: "Show a job and its events",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := cl().GetJob(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(d, err)
			}
			printDetail(d)
			return nil
		},
	}
	waitCmd := &cobra.Command{
		Use:   "wait <job-id>",
		Short: "Wait until a job finishes",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return waitAndPrint(cmd.Context(), args[0]) },
	}
	cancel := &cobra.Command{
		Use:   "cancel <job-id>",
		Short: "Cancel a job that has not started yet",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			j, err := cl().CancelJob(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(j, err)
			}
			fmt.Printf("%s is %s\n", j.ID, j.State)
			return nil
		},
	}
	c.AddCommand(create, list, get, waitCmd, cancel)
	return c
}

func waitAndPrint(ctx context.Context, id string) error {
	d, err := cl().WaitJob(ctx, id, 2*time.Second)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(d)
	}
	printDetail(d)
	if d.Job.State != api.JobSucceeded {
		return fmt.Errorf("job %s ended %s", d.Job.ID, d.Job.State)
	}
	return nil
}

func printDetail(d api.JobDetail) {
	j := d.Job
	fmt.Printf("id:         %s\ntype:       %s\nhost:       %s (%s)\nstate:      %s\n", j.ID, j.Type, j.Hostname, j.Env, j.State)
	fmt.Printf("created:    %s by %s\nnot before: %s\nstarted:    %s\nfinished:   %s\n", ts(&j.CreatedAt), j.CreatedBy, ts(j.NotBefore), ts(j.StartedAt), ts(j.FinishedAt))
	if j.Message != "" {
		fmt.Println("message:   ", j.Message)
	}
	if len(j.Params) > 0 {
		fmt.Println("params:    ", string(j.Params))
	}
	if len(j.Result) > 0 {
		fmt.Println("result:    ", string(j.Result))
	}
	if len(d.Events) > 0 {
		fmt.Println("events:")
		for _, e := range d.Events {
			t := e.Time
			line := "  " + ts(&t) + "  "
			if e.State != "" {
				line += string(e.State) + " "
			}
			if e.Progress > 0 {
				line += fmt.Sprintf("%3.0f%% ", e.Progress*100)
			}
			fmt.Println(line + e.Message)
		}
	}
}

// ---------- role ----------

func roleCmd() *cobra.Command {
	c := &cobra.Command{Use: "role", Short: "Grant roles (admin only)"}
	set := &cobra.Command{
		Use:   "set <os-user> <prod|stg|dev> <viewer|operator|admin>",
		Short: "Grant a role to an OS user of the management server in one env",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, a []string) error {
			r := api.UserRole{User: a[0], Env: api.Env(a[1]), Role: api.Role(a[2])}
			if err := cl().SetRole(cmd.Context(), r); err != nil {
				return err
			}
			fmt.Printf("%s is now %s in %s\n", r.User, r.Role, r.Env)
			return nil
		},
	}
	c.AddCommand(set)
	return c
}
