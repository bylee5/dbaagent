package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/opclient"
)

// diagnostic capture (docs/diag.md 10).

func diagCmd() *cobra.Command {
	c := &cobra.Command{Use: "diag", Short: "Diagnostic captures: DB and OS state taken when a trigger fires"}
	c.AddCommand(diagListCmd(), diagShowCmd(), diagSearchCmd(), diagDownloadCmd(), diagCaptureCmd(), diagDeleteCmd(), diagPolicyCmd())
	return c
}

func humanBytes(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB"} {
		if f < 1024 {
			if u == "B" {
				return fmt.Sprintf("%d%s", n, u)
			}
			return fmt.Sprintf("%.1f%s", f, u)
		}
		f /= 1024
	}
	return fmt.Sprintf("%.1fTB", f)
}

func diagTriggerText(d api.DiagCapture) string {
	t := d.Trigger
	if v, ok := d.Values[d.Trigger]; ok {
		t += "=" + diagNum(v)
	}
	return t
}

// diagNum prints a trigger value as the web does: whole numbers as they are, others to 2 places.
func diagNum(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

func diagListCmd() *cobra.Command {
	var f opclient.DiagFilter
	var since time.Duration
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List captures, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if since > 0 {
				f.From = time.Now().Add(-since).UTC().Format(time.RFC3339)
			}
			list, err := cl().ListDiagCaptures(cmd.Context(), f)
			if err != nil || asJSON {
				return orJSON(list, err)
			}
			w := table()
			fmt.Fprintln(w, "ID\tENV\tHOST\tENGINE\tTRIGGER\tSTARTED\tSTATUS\tSIZE\tFILES\tNOTE")
			for _, d := range list {
				st := d.Status
				if d.Stopped != "" {
					st += "(stopped:" + d.Stopped + ")"
				}
				if d.Status != api.DiagOK && d.Message != "" {
					st += ": " + d.Message
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", d.ID, d.Env, d.Hostname, d.Engine, diagTriggerText(d),
					ts(&d.StartedAt), st, humanBytes(d.Size), len(d.Files), d.Note)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&f.Env, "env", "", "prod | stg | dev")
	cmd.Flags().StringVar(&f.Host, "host", "", "server")
	cmd.Flags().StringVar(&f.Engine, "engine", "", "mysql | mongodb | postgresql")
	cmd.Flags().StringVar(&f.Trigger, "trigger", "", "trigger name, or manual")
	cmd.Flags().StringVar(&f.Status, "status", "", "ok | failed | deleted")
	cmd.Flags().DurationVar(&since, "since", 0, "only captures started within this long (24h, 168h)")
	cmd.Flags().IntVar(&f.Limit, "limit", 200, "at most this many (1-1000)")
	return cmd
}

func diagShowCmd() *cobra.Command {
	var file string
	var page int
	cmd := &cobra.Command{
		Use:   "show <capture-id>",
		Short: "Show a capture and its files, or one file (--file, --page)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := cl().GetDiagCapture(ctx, args[0])
			if err != nil {
				return err
			}
			if file != "" {
				name := file
				if !strings.Contains(name, "-") || !diagHas(d, name) {
					name = diagFileOf(d, file) // a kind: processlist
				}
				if name == "" {
					return fmt.Errorf("capture %s has no file %s", d.ID, file)
				}
				return cl().DiagFile(ctx, d.ID, name, page, os.Stdout)
			}
			if asJSON {
				return printJSON(d)
			}
			fmt.Printf("id:       %s\nserver:   %s (%s) %s\ntrigger:  %s\n", d.ID, d.Hostname, d.Env, d.Engine, diagTriggerText(d))
			for _, k := range slices.Sorted(maps.Keys(d.Values)) {
				if k != d.Trigger {
					fmt.Printf("          %s=%s\n", k, diagNum(d.Values[k]))
				}
			}
			fmt.Printf("time:     %s - %s\nstatus:   %s %s\n", ts(&d.StartedAt), ts(&d.FinishedAt), d.Status, d.Message)
			if d.JobID != "" {
				fmt.Println("job:     ", d.JobID)
			}
			if d.Note != "" {
				fmt.Println("note:    ", d.Note)
			}
			if d.Stopped != "" {
				fmt.Println("stopped: ", d.Stopped)
			}
			fmt.Printf("bundle:   %s, sha256 %s\n", humanBytes(d.Size), d.SHA256)
			for _, n := range d.Dropped {
				fmt.Println("dropped: ", n)
			}
			for _, e := range d.Errors {
				fmt.Println("error:   ", e)
			}
			w := table()
			fmt.Fprintln(w, "\nFILE\tSIZE")
			for _, f := range d.Files {
				fmt.Fprintf(w, "%s\t%s\n", f.Name, humanBytes(f.Size))
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "print this file: its name, or its kind (processlist, mysqladmin, serverstatus, ...)")
	cmd.Flags().IntVar(&page, "page", 0, "with --file: only this sample (1 is the first)")
	return cmd
}

func diagHas(d api.DiagCapture, name string) bool {
	for _, f := range d.Files {
		if f.Name == name {
			return true
		}
	}
	return false
}

func diagFileOf(d api.DiagCapture, kind string) string {
	for _, f := range d.Files {
		if _, k, ok := strings.Cut(f.Name, "-"); ok && k == kind {
			return f.Name
		}
	}
	return ""
}

func diagSearchCmd() *cobra.Command {
	var file string
	var context int
	cmd := &cobra.Command{
		Use:   "search <capture-id> <text>",
		Short: "Find text in a capture's files (case ignored, not a pattern)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if file != "" && !strings.Contains(file, "_") {
				d, err := cl().GetDiagCapture(ctx, args[0])
				if err != nil {
					return err
				}
				if n := diagFileOf(d, file); n != "" {
					file = n
				}
			}
			res, err := cl().SearchDiagCapture(ctx, args[0], args[1], file, context)
			if err != nil || asJSON {
				return orJSON(res, err)
			}
			if len(res) == 0 {
				fmt.Println("no match")
			}
			for _, f := range res {
				fmt.Printf("== %s\n", f.File)
				for _, l := range f.Lines {
					switch {
					case l.Line == 0:
						fmt.Println("--")
					case l.Match:
						fmt.Printf("%6d: %s\n", l.Line, l.Text)
					default:
						fmt.Printf("%6d- %s\n", l.Line, l.Text)
					}
				}
				if f.Full {
					fmt.Println("(more matches left out)")
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "only this file (name or kind)")
	cmd.Flags().IntVar(&context, "context", 0, "lines around each match (0-20)")
	return cmd
}

func diagDownloadCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "download <capture-id>",
		Short: "Save the capture's tar.gz",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := cl().GetDiagCapture(ctx, args[0])
			if err != nil {
				return err
			}
			if out == "" {
				out = fmt.Sprintf("%s-%s-%s.tar.gz", d.Hostname, d.Engine, d.ID)
			}
			var w io.Writer = os.Stdout
			if out != "-" {
				f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil {
					return err
				}
				defer f.Close()
				w = f
			}
			if err := cl().DiagDownload(ctx, d.ID, w); err != nil {
				if out != "-" {
					_ = os.Remove(out)
				}
				return err
			}
			if out != "-" {
				fmt.Fprintf(os.Stderr, "saved %s (%s)\n", out, humanBytes(d.Size))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&out, "output", "o", "", "file to write (default <host>-<engine>-<id>.tar.gz; - for stdout)")
	return cmd
}

func diagCaptureCmd() *cobra.Command {
	var req api.DiagCaptureRequest
	cmd := &cobra.Command{
		Use:   "capture <host>",
		Short: "Take a capture now (a diag_capture job; operator)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.Hostname = args[0]
			j, err := cl().CreateDiagCapture(cmd.Context(), req)
			if err != nil || asJSON {
				return orJSON(j, err)
			}
			fmt.Printf("job %s created; the capture shows in dbactl diag list --host %s when the job ends (dbactl job get %s)\n", j.ID, j.Hostname, j.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&req.Engine, "engine", "", "mysql | mongodb | postgresql (required)")
	cmd.Flags().IntVar(&req.RunTimeSec, "run-time", 0, "seconds to collect (5-300; default the policy's)")
	cmd.Flags().StringVar(&req.Note, "note", "", "why (shown with the capture)")
	_ = cmd.MarkFlagRequired("engine")
	return cmd
}

func diagDeleteCmd() *cobra.Command {
	var confirm string
	cmd := &cobra.Command{
		Use:   "delete <capture-id>",
		Short: "Delete a capture's bundle (operator; admin in prod)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := cl().GetDiagCapture(ctx, args[0])
			if err != nil {
				return err
			}
			if confirm != d.Hostname {
				return fmt.Errorf("deleting capture %s of %s cannot be undone: add --confirm %s", d.ID, d.Hostname, d.Hostname)
			}
			if err := cl().DeleteDiagCapture(ctx, d.ID); err != nil {
				return err
			}
			fmt.Println("deleted", d.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&confirm, "confirm", "", "the capture's host name")
	return cmd
}

func diagPolicyText(p api.DiagPolicy) string {
	var ts []string
	for _, t := range p.Triggers {
		ts = append(ts, diagTriggerSpec(t))
	}
	if len(ts) == 0 {
		return "-"
	}
	return strings.Join(ts, " ")
}

// diagTriggerSpec writes a trigger as name:source:var[/s]>valuexN, the form --trigger reads.
func diagTriggerSpec(t api.DiagTrigger) string {
	v := t.Var
	if t.Delta {
		v += "/s"
	}
	return fmt.Sprintf("%s:%s:%s%s%sx%d", t.Name, t.Source, v, t.Op, strconv.FormatFloat(t.Value, 'f', -1, 64), t.Cycles)
}

var triggerSpecRe = regexp.MustCompile(`^([a-z][a-z0-9_]*):([a-z_]+):(.*?)(/s)?([<>])(-?[0-9.]+(?:e[0-9]+)?)(?:x([0-9]+))?$`)

// parseTriggerSpec reads name:source:var[/s]>value[xN], e.g. threads_running:status:Threads_running>150x5,
// qps:status:Questions/s>20000x3, lag:replica_lag:>300x3, conns:server_status:connections.current>5000.
func parseTriggerSpec(s string) (api.DiagTrigger, error) {
	m := triggerSpecRe.FindStringSubmatch(s)
	if m == nil {
		return api.DiagTrigger{}, fmt.Errorf("--trigger %q: name:source:var[/s]>value[xN] (threads_running:status:Threads_running>150x5)", s)
	}
	v, err := strconv.ParseFloat(m[6], 64)
	if err != nil {
		return api.DiagTrigger{}, fmt.Errorf("--trigger %q: value %q", s, m[6])
	}
	n := 1
	if m[7] != "" {
		n, _ = strconv.Atoi(m[7])
	}
	return api.DiagTrigger{Name: m[1], Source: m[2], Var: m[3], Delta: m[4] != "", Op: m[5], Value: v, Cycles: n}, nil
}

func diagPolicyCmd() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "Diagnostic capture settings per server and engine (off until turned on)"}
	list := &cobra.Command{
		Use:   "get [<host>]",
		Short: "Show the policies of every server, or of one",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := ""
			if len(args) == 1 {
				host = args[0]
			}
			ps, err := cl().ListDiagPolicies(cmd.Context(), host)
			if err != nil || asJSON {
				return orJSON(ps, err)
			}
			w := table()
			fmt.Fprintln(w, "ENV\tHOST\tENGINE\tENABLED\tRUN\tCOOLDOWN\tMAX/H\tKEEP\tNOTIFY\tOPTIONS\tTRIGGERS\tUPDATED")
			for _, p := range ps {
				upd := "-"
				if !p.Builtin {
					upd = p.UpdatedBy + " " + p.UpdatedAt.UTC().Format(time.RFC3339)
				}
				var opts []string
				if p.Options.Lsof {
					opts = append(opts, "lsof")
				}
				if p.Options.Pmap {
					opts = append(opts, "pmap")
				}
				if len(opts) == 0 {
					opts = []string{"-"}
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%ds\t%ds\t%d\t%dd\t%s\t%s\t%s\t%s\n", p.Env, p.Hostname, p.Engine, yesNo(p.Enabled), p.RunTimeSec,
					p.CooldownSec, p.MaxPerHour, p.KeepDays, p.Notify, strings.Join(opts, ","), diagPolicyText(p), upd)
			}
			return w.Flush()
		},
	}

	var (
		engine                     string
		enable, disable, clear     bool
		runTime, cooldown, perHour int
		keepDays                   int
		notify                     string
		triggers, drop             []string
		lsof, pmap                 bool
	)
	set := &cobra.Command{
		Use:   "set <host>",
		Short: "Change a server's policy for one engine (operator)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if enable && disable {
				return errors.New("--enable or --disable, not both")
			}
			p, err := cl().GetDiagPolicy(ctx, args[0], engine)
			if err != nil {
				return err
			}
			fl := cmd.Flags()
			if enable || disable {
				p.Enabled = enable
			}
			if fl.Changed("run-time") {
				p.RunTimeSec = runTime
			}
			if fl.Changed("cooldown") {
				p.CooldownSec = cooldown
			}
			if fl.Changed("max-per-hour") {
				p.MaxPerHour = perHour
			}
			if fl.Changed("keep-days") {
				p.KeepDays = keepDays
			}
			if fl.Changed("notify") {
				p.Notify = notify
			}
			if fl.Changed("lsof") {
				p.Options.Lsof = lsof
			}
			if fl.Changed("pmap") {
				p.Options.Pmap = pmap
			}
			if clear {
				p.Triggers = nil
			}
			for _, name := range drop {
				for i, t := range p.Triggers {
					if t.Name == name {
						p.Triggers = append(p.Triggers[:i], p.Triggers[i+1:]...)
						break
					}
				}
			}
			for _, spec := range triggers {
				t, err := parseTriggerSpec(spec)
				if err != nil {
					return err
				}
				replaced := false
				for i := range p.Triggers {
					if p.Triggers[i].Name == t.Name {
						p.Triggers[i], replaced = t, true
					}
				}
				if !replaced {
					p.Triggers = append(p.Triggers, t)
				}
			}
			got, err := cl().PutDiagPolicy(ctx, p)
			if err != nil || asJSON {
				return orJSON(got, err)
			}
			fmt.Printf("%s %s: enabled=%s run=%ds cooldown=%ds max/h=%d keep=%dd notify=%s\ntriggers: %s\n", got.Hostname, got.Engine, yesNo(got.Enabled),
				got.RunTimeSec, got.CooldownSec, got.MaxPerHour, got.KeepDays, got.Notify, diagPolicyText(got))
			return nil
		},
	}
	f := set.Flags()
	f.StringVar(&engine, "engine", "", "mysql | mongodb | postgresql (required)")
	f.BoolVar(&enable, "enable", false, "turn the trigger on")
	f.BoolVar(&disable, "disable", false, "turn the trigger off")
	f.IntVar(&runTime, "run-time", 30, "seconds a capture collects (5-300)")
	f.IntVar(&cooldown, "cooldown", 300, "seconds after a capture before the next")
	f.IntVar(&perHour, "max-per-hour", 4, "captures a trigger may take in an hour")
	f.IntVar(&keepDays, "keep-days", 14, "days a capture is kept")
	f.StringVar(&notify, "notify", "info", "off | info: tell Slack of trigger captures")
	f.StringArrayVar(&triggers, "trigger", nil, "add or replace a trigger: name:source:var[/s]>value[xN] (sources status, replica_lag, server_status, pg_stat, cpu; /s compares the rate)")
	f.StringArrayVar(&drop, "drop-trigger", nil, "remove the trigger of this name")
	f.BoolVar(&clear, "clear-triggers", false, "remove every trigger first")
	f.BoolVar(&lsof, "lsof", false, "also list the engine's open files")
	f.BoolVar(&pmap, "pmap", false, "also save the engine's memory map (pmap -x)")
	_ = set.MarkFlagRequired("engine")
	c.AddCommand(list, set)
	return c
}
