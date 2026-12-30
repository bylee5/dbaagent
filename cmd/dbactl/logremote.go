package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
)

// Remote log sources (docs/log-collection.md 3.4-3.6, 7.3, 12).

type sourceFlags struct {
	env, kind, region, endpoint, bucket, prefix, groupPrefix, streamPrefix string
	groups, engines, types                                                 []string
	interval                                                               int
	mssqlUser, format, variant, encoding, hostFrom, collector, startAt     string
	noSkipManaged, enable, disable                                         bool
	note, hostBy                                                           string
}

func (sf *sourceFlags) add(c *cobra.Command, withKind bool) {
	f := c.Flags()
	f.StringVar(&sf.env, "env", "", "env: rds the env of instances without an env tag; s3, cloudwatch the env of the rows; ec2, upload who may change it")
	if withKind {
		f.StringVar(&sf.kind, "kind", "", "rds, ec2, upload, s3 or cloudwatch")
	}
	f.StringVar(&sf.region, "region", "", "AWS region (add: "+api.LogDefaultRegion+" when not given)")
	f.StringVar(&sf.endpoint, "endpoint", "", "S3-compatible or AWS API endpoint (https unless loopback)")
	f.StringVar(&sf.bucket, "bucket", "", "bucket (s3; upload: empty means the collector's backup.bucket)")
	f.StringVar(&sf.prefix, "prefix", "", "key prefix (s3)")
	f.StringSliceVar(&sf.groups, "group", nil, "log groups (cloudwatch)")
	f.StringVar(&sf.groupPrefix, "group-prefix", "", "log group prefix (cloudwatch; ec2: default /aws/ec2/instance/)")
	f.StringVar(&sf.streamPrefix, "stream-prefix", "", "log stream prefix (cloudwatch)")
	f.StringSliceVar(&sf.engines, "engines", nil, "rds: only these engines (mysql, postgresql, mssql)")
	f.StringSliceVar(&sf.types, "type", nil, "ec2: a {type} alias as type=format, e.g. errlog=mysql_error")
	f.IntVar(&sf.interval, "interval", 0, "read interval in seconds (CloudWatch 10-600, default 30; S3 30-3600, default 60)")
	f.StringVar(&sf.mssqlUser, "mssql-audit-user", "", "rds: read-only login for SQL Server audit (password: dbactl log secret set mssql.<name>)")
	f.StringVar(&sf.format, "format", "", "s3, cloudwatch: "+strings.Join(api.LogRemoteFormats, ", "))
	f.StringVar(&sf.variant, "variant", "", "rds: RDS times and headers")
	f.StringVar(&sf.encoding, "encoding", "", "S3 files without a BOM: utf-8 (default), utf-16le, utf-16be")
	f.StringVar(&sf.hostFrom, "host-from", "", "s3, cloudwatch: regexp with (?P<host>…) over the key or the log stream name")
	f.StringVar(&sf.hostBy, "host-by", "", "cloudwatch: group reads --host-from over the log group name (one host a group, e.g. a DMS instance; the stream goes to attrs.log_stream); empty: the stream name")
	f.BoolVar(&sf.noSkipManaged, "no-skip-managed", false, "also read servers whose dba-agent reads the same log locally")
	f.StringVar(&sf.collector, "collector", "", "collector agent hostname (default: the only collector)")
	f.StringVar(&sf.startAt, "start-at", "", "read nothing older than this (RFC 3339)")
	f.BoolVar(&sf.enable, "enable", false, "turn the source on")
	f.BoolVar(&sf.disable, "disable", false, "turn the source off")
	f.StringVar(&sf.note, "note", "", "note")
}

// apply sets the flags given on cmd onto src.
func (sf *sourceFlags) apply(cmd *cobra.Command, src *api.LogSource) error {
	ch := cmd.Flags().Changed
	if sf.enable && sf.disable {
		return errors.New("--enable or --disable, not both")
	}
	set := func(name string, dst *string, v string) {
		if ch(name) {
			*dst = v
		}
	}
	if ch("env") {
		src.Env = api.Env(sf.env)
	}
	set("kind", &src.Kind, sf.kind)
	l := &src.Location
	set("region", &l.Region, sf.region)
	set("endpoint", &l.Endpoint, sf.endpoint)
	set("bucket", &l.Bucket, sf.bucket)
	set("prefix", &l.Prefix, sf.prefix)
	set("group-prefix", &l.GroupPrefix, sf.groupPrefix)
	set("stream-prefix", &l.StreamPrefix, sf.streamPrefix)
	set("mssql-audit-user", &l.MSSQLAuditUser, sf.mssqlUser)
	if ch("group") {
		l.Groups = sf.groups
	}
	if ch("engines") {
		l.Engines = sf.engines
	}
	if ch("type") {
		l.Types = map[string]string{}
		for _, t := range sf.types {
			k, v, ok := strings.Cut(t, "=")
			if !ok {
				return fmt.Errorf("--type %q: type=format", t)
			}
			l.Types[k] = v
		}
	}
	if ch("interval") {
		l.IntervalSec = sf.interval
	}
	set("format", &src.Format, sf.format)
	set("variant", &src.Variant, sf.variant)
	set("encoding", &src.Encoding, sf.encoding)
	set("host-from", &src.HostFrom, sf.hostFrom)
	set("host-by", &src.HostBy, sf.hostBy)
	set("note", &src.Note, sf.note)
	if ch("collector") {
		src.Collector, src.CollectorID = sf.collector, ""
	}
	if ch("no-skip-managed") {
		src.SkipManaged = !sf.noSkipManaged
	}
	if ch("start-at") {
		if sf.startAt == "" {
			src.StartAt = nil
		} else {
			t, err := time.Parse(time.RFC3339, sf.startAt)
			if err != nil {
				return fmt.Errorf("--start-at: %v", err)
			}
			src.StartAt = &t
		}
	}
	if sf.enable || sf.disable {
		src.Enabled = sf.enable
	}
	return nil
}

func printSources(list []api.LogSource) error {
	w := table()
	fmt.Fprintln(w, "NAME\tENV\tKIND\tWHERE\tFORMAT\tCOLLECTOR\tENABLED\tUPDATED")
	for _, s := range list {
		l := s.Location
		where := l.Region
		switch s.Kind {
		case api.LogKindS3:
			where = "s3://" + l.Bucket + "/" + l.Prefix
		case api.LogKindUpload:
			b := l.Bucket
			if b == "" {
				b = "(backup.bucket)"
			}
			where = "s3://" + b + "/backups/<env>/<host>/logs/"
		case api.LogKindCloudWatch:
			where = strings.Join(l.Groups, ",") + l.GroupPrefix
		case api.LogKindEC2:
			where = l.Region + " /aws/ec2/instance/{host}/{type}"
		case api.LogKindRDS:
			where = l.Region + " /aws/rds/..."
			if len(l.Engines) > 0 {
				where += " " + strings.Join(l.Engines, ",")
			}
		}
		f := s.Format
		if f == "" {
			f = "(per server)"
		}
		col := s.Collector
		if col == "" {
			col = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s %s\n", s.Name, s.Env, s.Kind, where, f, col, yesNo(s.Enabled), s.UpdatedBy,
			s.UpdatedAt.UTC().Format(time.RFC3339))
	}
	return w.Flush()
}

func logSourceCmd() *cobra.Command {
	c := &cobra.Command{Use: "source", Short: "Remote log sources read by the collector agent (RDS, EC2 CloudWatch, S3 uploads)"}
	list := &cobra.Command{
		Use:   "list",
		Short: "List the remote sources",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := cl().ListLogSources(cmd.Context())
			if err != nil || asJSON {
				return orJSON(l, err)
			}
			return printSources(l)
		},
	}
	get := &cobra.Command{
		Use:   "get <name>",
		Short: "Show one source (JSON)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := cl().GetLogSource(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return printJSON(s)
		},
	}
	var addF, setF sourceFlags
	var addNoCheck, setNoCheck bool
	add := &cobra.Command{
		Use:   "add <name>",
		Short: "Register a source, on by default (admin; rds, ec2, upload need an admin of every env; audited)",
		Example: `  dbactl log source add rds-prod --env prod --kind rds --region ap-northeast-2 --collector dba-controller-01
  dbactl log source add ec2-cw --env prod --kind ec2 --region ap-northeast-2
  dbactl log source add ec2-s3 --env prod --kind upload
  dbactl log source add old-slow --env prod --kind s3 --bucket logs --region ap-northeast-2 --prefix old/ \
         --format mysql_slow --host-from 'old/(?P<host>[^/]+)/'
  dbactl log source add dms-prod --env prod --kind cloudwatch --region ap-northeast-2 --group dms-prod-01 \
         --stream-prefix dms-task- --format dms_task --host-by group --host-from '^(?P<host>.+)$'`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if _, err := cl().GetLogSource(ctx, args[0]); err == nil {
				return fmt.Errorf("source %s exists: dbactl log source set %s", args[0], args[0])
			}
			src := api.LogSource{Name: args[0], SkipManaged: true, Enabled: true}
			if err := addF.apply(cmd, &src); err != nil {
				return err
			}
			if src.Location.Region == "" && src.Kind != api.LogKindUpload {
				src.Location.Region = api.LogDefaultRegion
			}
			if err := checkBeforeSave(cmd, src, addNoCheck); err != nil {
				return err
			}
			out, err := cl().PutLogSource(ctx, src)
			if err != nil || asJSON {
				return orJSON(out, err)
			}
			return printSources([]api.LogSource{out})
		},
	}
	addF.add(add, true)
	add.Flags().BoolVar(&addNoCheck, "no-check", false, "save without the log_source_check first (7.4)")
	set := &cobra.Command{
		Use:   "set <name>",
		Short: "Change a source; only the flags given change (--collector hands it to another agent, 7.3)",
		Example: `  dbactl log source set rds-prod --collector dba-collector-02
  dbactl log source set rds-prod --disable`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			src, err := cl().GetLogSource(ctx, args[0])
			if err != nil {
				return err
			}
			if err := setF.apply(cmd, &src); err != nil {
				return err
			}
			if err := checkBeforeSave(cmd, src, setNoCheck); err != nil {
				return err
			}
			out, err := cl().PutLogSource(ctx, src)
			if err != nil || asJSON {
				return orJSON(out, err)
			}
			return printSources([]api.LogSource{out})
		},
	}
	setF.add(set, false)
	set.Flags().BoolVar(&setNoCheck, "no-check", false, "save without the log_source_check first (7.4)")
	check := &cobra.Command{
		Use:   "check <name>",
		Short: "Run a log_source_check: the collector lists the source and reads a sample, sending nothing (7.4)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := cl().GetLogSource(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			r, err := runSourceCheck(cmd, src)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(r)
			}
			printSourceCheck(r)
			if !r.OK {
				return errors.New("check failed")
			}
			return nil
		},
	}
	var bf struct{ env, kind, region, endpoint, bucket, prefix, groupPrefix, group, streamPrefix, collector string }
	browse := &cobra.Command{
		Use:   "browse",
		Short: "List what is at a place before making a source: CloudWatch log groups or a group's streams, S3 prefixes and objects (admin of the env; names only)",
		Example: `  dbactl log source browse --env prod --kind cloudwatch --region ap-northeast-2 --group-prefix dms-
  dbactl log source browse --env prod --kind cloudwatch --region ap-northeast-2 --group dms-prod-01 --stream-prefix dms-task-
  dbactl log source browse --env prod --kind s3 --region ap-northeast-2 --bucket my-log-bucket --prefix mysql/`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req := api.LogBrowseRequest{Env: api.Env(bf.env), Kind: bf.kind, Group: bf.group, Collector: bf.collector,
				Location: api.LogLocation{Region: bf.region, Endpoint: bf.endpoint, Bucket: bf.bucket, Prefix: bf.prefix,
					GroupPrefix: bf.groupPrefix, StreamPrefix: bf.streamPrefix}}
			if err := req.Validate(); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
			defer cancel()
			j, err := cl().BrowseLogSources(ctx, req)
			if err != nil {
				return err
			}
			d, err := cl().WaitJob(ctx, j.ID, time.Second)
			if err != nil {
				return err
			}
			if d.Job.State != api.JobSucceeded {
				return fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
			}
			var r api.LogBrowseResult
			if err := json.Unmarshal(d.Job.Result, &r); err != nil {
				return fmt.Errorf("job %s result: %w", d.Job.ID, err)
			}
			if asJSON {
				return printJSON(r)
			}
			if r.Error != "" {
				return errors.New(r.Error)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			at := func(t *time.Time) string {
				if t == nil {
					return ""
				}
				return t.UTC().Format(time.RFC3339)
			}
			for _, g := range r.Groups {
				fmt.Fprintf(w, "group\t%s\t%d\n", g.Name, g.Bytes)
			}
			for _, s := range r.Streams {
				fmt.Fprintf(w, "stream\t%s\t%s\n", s.Name, at(s.Last))
			}
			for _, p := range r.Prefixes {
				fmt.Fprintf(w, "prefix\t%s\t\n", p)
			}
			for _, o := range r.Objects {
				fmt.Fprintf(w, "object\t%s\t%d\t%s\n", o.Name, o.Bytes, at(o.Last))
			}
			_ = w.Flush()
			if r.More {
				fmt.Println("(cut short: narrow the prefix)")
			}
			return nil
		},
	}
	bfl := browse.Flags()
	bfl.StringVar(&bf.env, "env", "", "env of the source to make (its admin may browse)")
	bfl.StringVar(&bf.kind, "kind", "", "cloudwatch or s3")
	bfl.StringVar(&bf.region, "region", api.LogDefaultRegion, "AWS region")
	bfl.StringVar(&bf.endpoint, "endpoint", "", "S3-compatible or AWS API endpoint (https unless loopback)")
	bfl.StringVar(&bf.bucket, "bucket", "", "s3: bucket (bucket lists are not read)")
	bfl.StringVar(&bf.prefix, "prefix", "", "s3: list under this prefix")
	bfl.StringVar(&bf.groupPrefix, "group-prefix", "", "cloudwatch: list the log groups under this prefix")
	bfl.StringVar(&bf.group, "group", "", "cloudwatch: list this log group's streams instead")
	bfl.StringVar(&bf.streamPrefix, "stream-prefix", "", "cloudwatch, with --group: streams under this prefix")
	bfl.StringVar(&bf.collector, "collector", "", "collector agent hostname (default: the only collector)")
	del := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a source and its positions (admin; audited)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cl().DeleteLogSource(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Println("deleted", args[0])
			return nil
		},
	}
	c.AddCommand(list, get, add, set, del, check, browse)
	return c
}

// remoteStatus lists the reported streams of a kind.
func remoteStatus(cmd *cobra.Command, kind string) ([]api.LogStatus, error) {
	list, err := cl().ListLogStatus(cmd.Context(), "")
	if err != nil {
		return nil, err
	}
	var out []api.LogStatus
	for _, s := range list {
		if k, _, ok := api.LogRemoteSourceOf(s.Source); ok && k == kind {
			out = append(out, s)
		}
	}
	return out, nil
}

func logRDSCmd() *cobra.Command {
	c := &cobra.Command{Use: "rds", Short: "RDS and Aurora instances the rds sources found (3.4)"}
	var source string
	list := &cobra.Command{
		Use:   "list",
		Short: "Each instance and log type: read (ok, failing …) or absent (export off)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := remoteStatus(cmd, api.LogKindRDS)
			if err != nil || asJSON {
				return orJSON(list, err)
			}
			w := table()
			fmt.Fprintln(w, "SOURCE\tINSTANCE\tTYPE\tSTATE\tLAG\tROWS\tNOTE")
			for _, s := range list {
				parts := strings.Split(s.Source, "/") // rds:<source>/<instance>/<type>
				if len(parts) != 3 || (source != "" && parts[0] != "rds:"+source) {
					continue
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%.0fs\t%d\t%s\n", strings.TrimPrefix(parts[0], "rds:"), parts[1], parts[2], s.State,
					s.LagSec, s.Lines, s.Error)
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&source, "source", "", "only this rds source")
	c.AddCommand(list)
	return c
}

func logEC2Cmd() *cobra.Command {
	c := &cobra.Command{Use: "ec2", Short: "EC2 servers without dba-agent that upload logs (3.5)"}
	var env, engine, pgPrefix, encoding string
	mapC := &cobra.Command{
		Use:   "map <hostname>",
		Short: "Give a server its env and engine (operator of the env; audited log.map)",
		Example: `  dbactl log ec2 map tup1-gamedb-02 --env prod --engine mssql --encoding utf-16le
  dbactl log ec2 map pg-batch-01 --env stg --engine postgresql --pg-prefix '%m [%p] '`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			h, err := cl().PutLogHostMap(cmd.Context(), api.LogHostMap{Hostname: strings.ToLower(args[0]), Env: api.Env(env),
				Engine: engine, PGPrefix: pgPrefix, Encoding: encoding})
			if err != nil || asJSON {
				return orJSON(h, err)
			}
			fmt.Printf("%s: env %s, engine %s\n", h.Hostname, h.Env, h.Engine)
			return nil
		},
	}
	f := mapC.Flags()
	f.StringVar(&env, "env", "", "prod, stg or dev")
	f.StringVar(&engine, "engine", "", strings.Join(api.LogRemoteEngines, ", "))
	f.StringVar(&pgPrefix, "pg-prefix", "", "PostgreSQL log_line_prefix when not '%t:%r:%u@%d:[%p]:'")
	f.StringVar(&encoding, "encoding", "", "S3 files without a BOM: utf-8, utf-16le, utf-16be")
	unmap := &cobra.Command{
		Use:   "unmap <hostname>",
		Short: "Remove a server's env and engine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return cl().DeleteLogHostMap(cmd.Context(), strings.ToLower(args[0]))
		},
	}
	var unmapped bool
	list := &cobra.Command{
		Use:   "list",
		Short: "The mapped servers, or (--unmapped) the groups not read because their server is unknown",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if unmapped {
				list, err := remoteStatus(cmd, api.LogKindEC2)
				if err != nil {
					return err
				}
				var out []api.LogStatus
				for _, s := range list {
					if s.State == api.LogStateUnmapped {
						out = append(out, s)
					}
				}
				if asJSON {
					return orJSON(out, nil)
				}
				w := table()
				fmt.Fprintln(w, "SOURCE\tHOST\tTYPE\tREPORTED")
				for _, s := range out {
					parts := strings.Split(s.Source, "/")
					if len(parts) == 3 {
						at := s.UpdatedAt
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", strings.TrimPrefix(parts[0], "ec2:"), parts[1], parts[2], kst(&at))
					}
				}
				return w.Flush()
			}
			list, err := cl().ListLogHostMap(cmd.Context())
			if err != nil || asJSON {
				return orJSON(list, err)
			}
			w := table()
			fmt.Fprintln(w, "HOST\tENV\tENGINE\tPG PREFIX\tENCODING\tUPDATED")
			for _, h := range list {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s %s\n", h.Hostname, h.Env, h.Engine, dash(h.PGPrefix), dash(h.Encoding), h.UpdatedBy,
					h.UpdatedAt.UTC().Format(time.RFC3339))
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&unmapped, "unmapped", false, "groups of servers with no env and engine")
	c.AddCommand(mapC, unmap, list)
	return c
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func logCollectorCmd() *cobra.Command {
	c := &cobra.Command{Use: "collector", Short: "Collector agents: read the remote sources (7.3)"}
	set := &cobra.Command{
		Use:   "set <host>",
		Short: "Make an agent a collector (admin in prod; audited)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := cl().SetLogCollector(cmd.Context(), args[0])
			if err != nil || asJSON {
				return orJSON(out, err)
			}
			fmt.Printf("%s is a collector (agent %s)\n", out.Hostname, out.AgentID)
			return nil
		},
	}
	unset := &cobra.Command{
		Use:   "unset <host>",
		Short: "No longer a collector; sources it reads keep it until set to another",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return cl().DeleteLogCollector(cmd.Context(), args[0])
		},
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List the collectors",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := cl().ListLogCollectors(cmd.Context())
			if err != nil || asJSON {
				return orJSON(l, err)
			}
			w := table()
			fmt.Fprintln(w, "HOST\tAGENT\tSET BY")
			for _, x := range l {
				fmt.Fprintf(w, "%s\t%s\t%s %s\n", x.Hostname, x.AgentID, x.UpdatedBy, x.UpdatedAt.UTC().Format(time.RFC3339))
			}
			return w.Flush()
		},
	}
	c.AddCommand(set, unset, list)
	return c
}

// checkBeforeSave runs a log_source_check before an enabled source is saved (7.4): a source that
// cannot be listed, read or parsed is not turned on.
func checkBeforeSave(cmd *cobra.Command, src api.LogSource, skip bool) error {
	if skip || !src.Enabled {
		return nil
	}
	fmt.Fprintf(os.Stderr, "checking %s on its collector (log_source_check; --no-check skips it)...\n", src.Name)
	r, err := runSourceCheck(cmd, src)
	if err != nil {
		return err
	}
	if !asJSON {
		printSourceCheck(r)
	}
	if !r.OK {
		return errors.New("the check failed: not saved (fix the cause, or save with --disable)")
	}
	return nil
}

func runSourceCheck(cmd *cobra.Command, src api.LogSource) (api.LogSourceCheckResult, error) {
	var r api.LogSourceCheckResult
	ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Minute)
	defer cancel()
	j, err := cl().CheckLogSource(ctx, src)
	if err != nil {
		return r, err
	}
	d, err := cl().WaitJob(ctx, j.ID, 2*time.Second)
	if err != nil {
		return r, err
	}
	if d.Job.State != api.JobSucceeded {
		return r, fmt.Errorf("job %s ended %s: %s", d.Job.ID, d.Job.State, d.Job.Message)
	}
	if err := json.Unmarshal(d.Job.Result, &r); err != nil {
		return r, fmt.Errorf("job %s result: %w", d.Job.ID, err)
	}
	return r, nil
}

func printSourceCheck(r api.LogSourceCheckResult) {
	if r.Error != "" {
		fmt.Println("error:", r.Error)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "STREAM\tSTATE\tROWS\tPARSE_FAILED\tERROR")
	for _, s := range r.Streams {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\n", s.Source, s.State, s.Rows, s.ParseFailed, s.Error)
	}
	_ = w.Flush()
	if r.More > 0 {
		fmt.Printf("%d more streams found, not sampled\n", r.More)
	}
	// the first rows of each stream: how the lines were split
	for _, s := range r.Streams {
		if len(s.Sample) == 0 {
			continue
		}
		fmt.Printf("\n%s sample:\n", s.Source)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, x := range s.Sample {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", x.TS, x.Host, x.Level, strings.ReplaceAll(x.Text, "\n", " "), sampleAttrs(x.Attrs))
		}
		_ = w.Flush()
	}
	fmt.Println("ok:", yesNo(r.OK))
}

func sampleAttrs(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = k + "=" + m[k]
	}
	return strings.Join(keys, " ")
}
