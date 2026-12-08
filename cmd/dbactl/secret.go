package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/controller/vault"
	"github.com/bylee5/dbaagent/internal/termpass"
)

func secretCmd() *cobra.Command {
	c := &cobra.Command{Use: "secret", Short: "Escrowed DB credentials (DESIGN 3.5)"}

	var host string
	list := &cobra.Command{
		Use:   "list",
		Short: "List escrowed secrets (names and versions, never values)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := cl().ListSecrets(cmd.Context(), host)
			if err != nil || asJSON {
				return orJSON(l, err)
			}
			w := table()
			fmt.Fprintln(w, "HOST\tENV\tNAME\tVERSION\tBY\tCREATED")
			for _, s := range l {
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", s.Hostname, s.Env, s.Name, s.Version, s.CreatedBy, ts(&s.CreatedAt))
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&host, "host", "", "only this host")

	var version int
	get := &cobra.Command{
		Use:   "get <host> <name>",
		Short: "Print a secret value (admin only; audited)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := cl().ReadSecret(cmd.Context(), args[0], args[1], version)
			if err != nil || asJSON {
				return orJSON(v, err)
			}
			fmt.Fprintf(os.Stderr, "%s/%s version %d (this read is audited)\n", args[0], v.Name, v.Version)
			fmt.Println(v.Value)
			return nil
		},
	}
	get.Flags().IntVar(&version, "version", 0, "version (default latest)")
	c.AddCommand(list, get)
	return c
}

func vaultCmd() *cobra.Command {
	c := &cobra.Command{Use: "vault", Short: "Controller master key (admin in every env)"}

	rekey := &cobra.Command{
		Use:   "rekey",
		Short: "Replace the master key and rewrap every secret",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := cl().Rekey(cmd.Context())
			if err != nil || asJSON {
				return orJSON(r, err)
			}
			fmt.Printf("new master key %s; %d secrets rewrapped\n", r.KeyID, r.Rewrapped)
			fmt.Println("the previous key backup no longer opens the escrow: run `dbactl vault export` now")
			return nil
		},
	}

	var out string
	export := &cobra.Command{
		Use:   "export --out <file>",
		Short: "Write the master key, CA and metadata DB credentials, encrypted with a passphrase",
		Long: `The backup is age-encrypted (scrypt) with a passphrase you type twice. Keep the file in the
restricted S3 prefix (Object Lock) and the passphrase with two people (DESIGN 3.5.5).
Restore on a rebuilt controller with: dba-controller -restore-keys <file>`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if out == "" {
				return errors.New("--out is required")
			}
			if _, err := os.Stat(out); err == nil {
				return fmt.Errorf("%s exists", out)
			}
			pass, err := termpass.Read(fmt.Sprintf("passphrase (at least %d characters): ", vault.MinPassphrase), true)
			if err != nil {
				return err
			}
			r, err := cl().ExportKeys(cmd.Context(), pass)
			if err != nil {
				return err
			}
			if err := os.WriteFile(out, []byte(r.Backup), 0o600); err != nil {
				return err
			}
			fmt.Printf("wrote %s with:\n", out)
			for _, f := range r.Files {
				fmt.Println("  " + f)
			}
			return nil
		},
	}
	export.Flags().StringVar(&out, "out", "", "output file (must not exist)")
	c.AddCommand(rekey, export)
	return c
}
