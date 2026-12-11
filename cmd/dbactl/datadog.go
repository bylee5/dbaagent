package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

func datadogCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "datadog",
		Short: "The Datadog API key datadog-agent installs use (docs/package-view.md 2.2)",
		Long: `datadog-agent is installed and updated like an exporter (dbactl change, dbactl rollout).
When a server has no /etc/datadog-agent/datadog.yaml, the agent writes one during the
install with the API key kept here, the controller's datadog.site, the host name and the
tags env:<env> and managed_by:dba-agent. An existing datadog.yaml is never replaced.`,
	}
	printStatus := func(st api.DatadogStatus) {
		if !st.KeySet {
			fmt.Printf("API key: not set (dbactl datadog key set)\nsite:    %s\n", st.Site)
			return
		}
		fmt.Printf("API key: set, version %d by %s at %s\nsite:    %s\n", st.Version, st.SetBy, kst(st.SetAt), st.Site)
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "Show whether the API key is set (never the key) and the site",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := cl().DatadogStatus(cmd.Context())
			if err != nil || asJSON {
				return orJSON(st, err)
			}
			printStatus(st)
			return nil
		},
	}
	key := &cobra.Command{Use: "key", Short: "The API key"}
	set := &cobra.Command{
		Use:   "set",
		Short: "Store a new API key, read from standard input (admin in every env; audited)",
		Example: `  dbactl datadog key set < dd-api-key.txt
  read -rs K && printf %s "$K" | dbactl datadog key set`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			k, err := readKey(os.Stdin)
			if err != nil {
				return err
			}
			st, err := cl().SetDatadogKey(cmd.Context(), k)
			if err != nil || asJSON {
				return orJSON(st, err)
			}
			printStatus(st)
			return nil
		},
	}
	key.AddCommand(set)
	c.AddCommand(status, key)
	return c
}

// readKey reads the first line of r.
func readKey(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, 4096)).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errors.New("no API key on standard input")
	}
	return line, nil
}
