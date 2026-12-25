package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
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
	restore := credentialJobCmd("restore <host>", "secret_restore",
		"Write the agent's local secret files back from the escrow; the database is not changed (prod: admin and --confirm)",
		`  dbactl secret restore db-stg-01 --engine mysql`,
		"mysql | mongodb | mssql | postgresql (required)")
	restore.Long = `For a host whose /etc/dba-agent/secrets file or exporter credentials were lost or overwritten.
Each account's latest escrow value must log in; then it is written back and checked
(docs/credential-reset.md 2). If the escrow value does not log in, use "dbactl credential reset".`
	c.AddCommand(list, get, restore)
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

	printVault := func(st api.VaultStatus) {
		state := "unsealed"
		if st.Sealed {
			state = "SEALED (run dbactl vault unseal)"
		}
		fmt.Printf("vault %s, mode %s", state, st.Mode)
		if st.KeyID != "" {
			fmt.Printf(", key %s", st.KeyID)
		}
		fmt.Println()
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "Whether the vault is sealed, and its mode (file or sealed)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := cl().VaultStatus(cmd.Context())
			if err != nil || asJSON {
				return orJSON(st, err)
			}
			printVault(st)
			return nil
		},
	}
	var disable bool
	seal := &cobra.Command{
		Use:   "seal [--disable]",
		Short: "Keep the master key only passphrase-encrypted on disk; the controller starts sealed",
		Long: `seal writes master.key.sealed (age, scrypt) with a passphrase you type twice and removes
master.key. The running controller stays unsealed; after a restart it refuses secret reads and
writes, web logins and alerts that need a secret until "dbactl vault unseal".
--disable writes master.key again and removes master.key.sealed (docs/credential-reset.md 4).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pass := ""
			if !disable {
				var err error
				if pass, err = termpass.Read(fmt.Sprintf("unseal passphrase (at least %d characters): ", vault.MinPassphrase), true); err != nil {
					return err
				}
			}
			st, err := cl().VaultSeal(cmd.Context(), pass, disable)
			if err != nil || asJSON {
				return orJSON(st, err)
			}
			printVault(st)
			if !disable {
				fmt.Println("keep the passphrase with two people; without it, restore the key backup (dbactl vault export)")
			}
			return nil
		},
	}
	seal.Flags().BoolVar(&disable, "disable", false, "turn sealed mode off (master.key in a file again)")
	unseal := &cobra.Command{
		Use:   "unseal",
		Short: "Open a sealed controller vault with the passphrase",
		RunE: func(cmd *cobra.Command, _ []string) error {
			pass, err := termpass.Read("unseal passphrase: ", false)
			if err != nil {
				return err
			}
			st, err := cl().VaultUnseal(cmd.Context(), pass)
			if err != nil || asJSON {
				return orJSON(st, err)
			}
			printVault(st)
			return nil
		},
	}
	c.AddCommand(rekey, export, status, seal, unseal)
	return c
}
