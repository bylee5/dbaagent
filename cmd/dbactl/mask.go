package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// maskCmd manages the mask sets of restores into another env (docs/masking.md 2).
func maskCmd() *cobra.Command {
	c := &cobra.Command{Use: "mask", Short: "Mask sets: the rules that mask a prod backup restored on a stg or dev server"}

	list := &cobra.Command{
		Use:   "list",
		Short: "List the mask sets",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ms, err := cl().ListMaskSets(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(ms)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tENGINE\tRULES\tUPDATED BY\tNOTE")
			for _, m := range ms {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", m.Name, m.Engine, len(m.Rules), m.UpdatedBy, m.Note)
			}
			return w.Flush()
		},
	}

	get := &cobra.Command{
		Use:   "get <name>",
		Short: "Show a mask set's rules",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := cl().GetMaskSet(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(m)
			}
			fmt.Printf("%s (%s) %s\n", m.Name, m.Engine, m.Note)
			for _, r := range m.Rules {
				line := "  " + r.String()
				if r.Value != "" {
					line += ":" + r.Value
				}
				fmt.Println(line)
			}
			return nil
		},
	}

	var engine, note, file string
	var rules []string
	set := &cobra.Command{
		Use:   "set <name> --engine mysql --rule db.table.column=method[:value]... | --file rules.json",
		Short: "Create or replace a mask set (prod admin)",
		Long: `Create or replace a mask set. Each --rule is db.table.column=method, or
db.table.column=fixed:<value>. Methods: hash (16 hex digits of sha256 with the job's salt),
email (u<hex>@example.invalid), keep_last4 (* but the last four), fixed, null. PostgreSQL tables
may be schema.table (db.schema.table.column); MongoDB fields may be nested (db.coll.a.b).
--file reads a JSON list of {"db","table","column","method","value"} instead.`,
		Example: `  dbactl mask set app-users --engine mysql --rule app.users.email=email --rule app.users.phone=keep_last4 \
    --rule app.users.name=fixed:홍길동 --note "회원 개인정보"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m := api.MaskSet{Name: args[0], Engine: engine, Note: note}
			if file != "" {
				b, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &m.Rules); err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
			}
			for _, s := range rules {
				r, err := parseMaskRule(engine, s)
				if err != nil {
					return err
				}
				m.Rules = append(m.Rules, r)
			}
			if err := m.Validate(); err != nil {
				return err
			}
			out, err := cl().PutMaskSet(cmd.Context(), m)
			if err != nil {
				return err
			}
			fmt.Printf("mask set %s (%s): %d rule(s)\n", out.Name, out.Engine, len(out.Rules))
			return nil
		},
	}
	f := set.Flags()
	f.StringVar(&engine, "engine", "", "mysql, mongodb, postgresql or mssql")
	f.StringArrayVar(&rules, "rule", nil, "db.table.column=method[:value] (repeat)")
	f.StringVar(&file, "file", "", "JSON list of rules")
	f.StringVar(&note, "note", "", "what the set is for")
	_ = set.MarkFlagRequired("engine")

	del := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a mask set (prod admin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return cl().DeleteMaskSet(cmd.Context(), args[0])
		},
	}
	c.AddCommand(list, get, set, del)
	return c
}

// parseMaskRule reads db.table.column=method[:value]. The column is everything after the
// table (a nested MongoDB field); a PostgreSQL table with a schema takes two parts.
func parseMaskRule(engine, s string) (api.MaskRule, error) {
	path, method, ok := strings.Cut(s, "=")
	if !ok {
		return api.MaskRule{}, fmt.Errorf("--rule %q: want db.table.column=method", s)
	}
	var r api.MaskRule
	if m, v, ok := strings.Cut(method, ":"); ok {
		r.Method, r.Value = m, v
	} else {
		r.Method = method
	}
	p := strings.Split(path, ".")
	switch {
	case (engine == api.EnginePostgreSQL || engine == api.EngineMSSQL) && len(p) == 4:
		r.DB, r.Table, r.Column = p[0], p[1]+"."+p[2], p[3]
	case engine == api.EngineMongoDB && len(p) >= 3:
		r.DB, r.Table, r.Column = p[0], p[1], strings.Join(p[2:], ".")
	case len(p) == 3:
		r.DB, r.Table, r.Column = p[0], p[1], p[2]
	default:
		return r, fmt.Errorf("--rule %q: want db.table.column", s)
	}
	return r, nil
}
