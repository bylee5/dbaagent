package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// storageCmd: the named S3 storages backups can go to (docs/backup-redesign.md 8.2, 11).
func storageCmd() *cobra.Command {
	c := &cobra.Command{Use: "storage", Short: "Backup storages: the default bucket and named S3 storages"}

	list := &cobra.Command{
		Use:   "list",
		Short: "List the storages, the default bucket first",
		RunE: func(cmd *cobra.Command, _ []string) error {
			sts, err := cl().ListStorages(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(sts)
			}
			w := table()
			fmt.Fprintln(w, "NAME\tBUCKET\tPREFIX\tREGION\tENDPOINT\tSSE\tNOTE\tBY")
			for _, s := range sts {
				by := s.UpdatedBy
				if s.Builtin {
					by = "(controller config)"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.Bucket, orDash(s.Prefix), s.Region, orDash(s.Endpoint), orDash(s.SSE), s.Note, by)
			}
			return w.Flush()
		},
	}

	var st api.Storage
	add := &cobra.Command{
		Use:   "add <name> --bucket <bucket> --region <region> [flags]",
		Short: "Add or change a named S3 storage (admin in every env)",
		Long: `Stores where the bucket is, not credentials: every agent reaches it with its own
instance role (PutObject, GetObject, ListBucket on the prefix) and the controller deletes from it
(DeleteObject). Policies and manual backups choose it with --storage <name>.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st.Name = args[0]
			out, err := cl().PutStorage(cmd.Context(), st)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(out)
			}
			fmt.Printf("storage %s: s3://%s/%s\n", out.Name, out.Bucket, out.Prefix)
			return nil
		},
	}
	af := add.Flags()
	af.StringVar(&st.Bucket, "bucket", "", "S3 bucket")
	af.StringVar(&st.Region, "region", "ap-northeast-2", "region of the bucket")
	af.StringVar(&st.Prefix, "prefix", "", "key prefix ending in /")
	af.StringVar(&st.Endpoint, "endpoint", "", "S3-compatible endpoint (https)")
	af.StringVar(&st.SSE, "sse", "", "AES256 or aws:kms (AWS default: AES256)")
	af.StringVar(&st.KMSKey, "kms-key", "", "KMS key id or ARN (with --sse aws:kms)")
	af.StringVar(&st.Note, "note", "", "what the storage is for")
	_ = add.MarkFlagRequired("bucket")

	del := &cobra.Command{
		Use:   "delete <name>",
		Short: "Remove a named storage no policy or backup uses (the bucket is left alone)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return cl().DeleteStorage(cmd.Context(), args[0])
		},
	}

	var host, location, storage, localPath string
	check := &cobra.Command{
		Use:   "check --host <host> [--location s3|local] [--storage <name>] [--local-path <dir>]",
		Short: "Check that a host can write and read a storage (a storage_check job)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := api.StorageCheckParams{Location: location, Storage: storage, LocalPath: localPath}
			params, _ := json.Marshal(p)
			j, err := cl().CreateJob(cmd.Context(), api.CreateJobRequest{Hostname: host, Type: "storage_check", Params: params})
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
			var r api.StorageCheckResult
			_ = json.Unmarshal(d.Job.Result, &r)
			if asJSON {
				return printJSON(r)
			}
			free := ""
			if r.FreeBytes > 0 {
				free = ", " + sizeOf(r.FreeBytes) + " free"
			}
			fmt.Printf("%s: %s writable=%s readable=%s (%dms%s)\n", host, r.Target, yesNo(r.Writable), yesNo(r.Readable), r.Millis, free)
			return nil
		},
	}
	cf := check.Flags()
	cf.StringVar(&host, "host", "", "the host that checks")
	cf.StringVar(&location, "location", api.LocationS3, "s3 or local")
	cf.StringVar(&storage, "storage", "", "named storage (s3; default bucket if empty)")
	cf.StringVar(&localPath, "local-path", api.DefaultLocalPath, "local directory (local)")
	_ = check.MarkFlagRequired("host")

	c.AddCommand(list, add, del, check)
	return c
}

// copiesOf: where a backup's live copies are, e.g. "local:/backup,s3:default".
func copiesOf(m api.Manifest) string {
	var out []string
	for _, c := range m.LiveCopies() {
		out = append(out, c.Name())
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, ",")
}

// printRestorePlan prints the controller's checks of a restore.
func printRestorePlan(p api.RestorePlan) {
	for _, c := range p.Checks {
		mark := map[string]string{"ok": "ok   ", "warn": "WARN ", "error": "ERROR"}[c.Level]
		fmt.Printf("%s %-7s %s\n", mark, c.Name, c.Message)
	}
	if len(p.Chain) > 1 {
		fmt.Printf("chain: %s\n", strings.Join(p.Chain, " -> "))
	}
	if p.Copy != "" {
		fmt.Printf("reads %s from %s; needs %s%s\n", sizeOf(p.Bytes), p.Copy, p.Role, map[bool]string{true: " and --confirm <host>"}[p.Confirm])
	}
}
