package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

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
	c.AddCommand(adopt)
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
