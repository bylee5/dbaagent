package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// ConfigApply is the config_apply job for PostgreSQL (docs/config-apply.md 7). The options go
// to conf.d/zz-config-apply.conf, read after every other file of the include_dir, so it wins
// over postgresql.conf and dba-agent.conf (only postgresql.auto.conf, ALTER SYSTEM, comes
// later). Before any reload the server reads the new file in pg_file_settings: a bad value or
// a postmaster setting that needs a restart is found while nothing has changed yet.
type ConfigApply struct{ *Engine }

// ConfigApplyFile is the file config_apply writes in the include_dir.
const ConfigApplyFile = "zz-config-apply.conf"

// configBlocked are settings other jobs own: paths, WAL archiving and recovery (PITR), the
// log the log collection parses, and the files the server reads its settings from.
var configBlocked = map[string]bool{
	"data_directory": true, "hba_file": true, "ident_file": true, "config_file": true, "include_dir": true,
	"include": true, "include_if_exists": true, "port": true, "unix_socket_directories": true,
	"archive_mode": true, "archive_command": true, "archive_library": true, "restore_command": true,
	"wal_level": true, "primary_conninfo": true, "primary_slot_name": true,
	"recovery_target": true, "recovery_target_time": true, "recovery_target_lsn": true,
	"recovery_target_name": true, "recovery_target_xid": true, "recovery_target_action": true,
	"recovery_target_inclusive": true, "recovery_target_timeline": true,
	"logging_collector": true, "log_directory": true, "log_filename": true, "log_line_prefix": true,
	"log_destination": true,
}

func (h ConfigApply) parse(j api.Job) (api.ConfigApplyParams, error) {
	var p api.ConfigApplyParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EnginePostgreSQL {
		return p, fmt.Errorf("engine %q: this handler applies postgresql settings", p.Engine)
	}
	if len(p.Set) == 0 {
		return p, errors.New("nothing to set")
	}
	for k, v := range p.Set {
		if !settingRE.MatchString(k) || len(k) > 63 {
			return p, fmt.Errorf("setting %q: a-z 0-9 _ .", k)
		}
		if strings.ContainsAny(v, "\n\r\x00") {
			return p, fmt.Errorf("setting %s: the value may not hold newlines", k)
		}
		if configBlocked[k] {
			return p, fmt.Errorf("setting %s is managed by the agent and cannot be set with config_apply", k)
		}
	}
	return p, nil
}

func (h ConfigApply) file() string { return filepath.Join(h.Paths.ConfDir, ConfigApplyFile) }

// ConfigApplyText renders zz-config-apply.conf: the settings earlier jobs wrote with this
// job's on top, in name order.
func ConfigApplyText(old, set map[string]string, jobID string) string {
	all := map[string]string{}
	for k, v := range old {
		all[k] = v
	}
	for k, v := range set {
		all[k] = v
	}
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "# written by dba-agent config_apply (last %s): settings applied with config_apply\n", jobID)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s = %s\n", k, quote(all[k]))
	}
	return b.String()
}

// FileSetting is one row of pg_file_settings with the setting's context from pg_settings.
type FileSetting struct {
	File, Name, Setting, Error, Context string
	Applied                             bool
}

// fileCheck is what pg_file_settings says about the new file before a reload.
type fileCheck struct {
	restart []string // our postmaster settings whose value differs from the running one
	bad     []string // values the server refuses (any file: a reload would apply nothing)
	hidden  []string // our settings a later file (postgresql.auto.conf) overrides
}

// CheckFileSettings sorts the rows: a postmaster setting reads "setting could not be applied"
// until a restart, any other error makes the server skip the whole reload.
func CheckFileSettings(rows []FileSetting, ours string, names map[string]bool) fileCheck {
	var c fileCheck
	last := map[string]FileSetting{} // the row that wins for each name
	for _, r := range rows {
		last[r.Name] = r
		if r.Error == "" {
			continue
		}
		if r.Context == "postmaster" && strings.Contains(r.Error, "could not be applied") {
			if r.File == ours && names[r.Name] {
				c.restart = append(c.restart, r.Name)
			}
			continue
		}
		c.bad = append(c.bad, fmt.Sprintf("%s = %s (%s): %s", r.Name, quote(r.Setting), filepath.Base(r.File), r.Error))
	}
	for n := range names {
		if r, ok := last[n]; ok && r.File != ours {
			c.hidden = append(c.hidden, fmt.Sprintf("%s (set again in %s)", n, filepath.Base(r.File)))
		}
	}
	sort.Strings(c.restart)
	sort.Strings(c.hidden)
	return c
}

const fsep = "\x1f"

func (h ConfigApply) fileSettings(ctx context.Context, opts map[string]string) ([]FileSetting, error) {
	out, err := h.asPostgres(ctx, opts, `SELECT concat_ws(chr(31), coalesce(f.sourcefile, ''), f.name,
  coalesce(f.setting, ''), f.applied, coalesce(replace(f.error, chr(10), ' '), ''), coalesce(s.context, ''))
FROM pg_file_settings f LEFT JOIN pg_settings s ON s.name = f.name ORDER BY f.seqno;`)
	if err != nil {
		return nil, err
	}
	var rows []FileSetting
	for _, l := range strings.Split(out, "\n") {
		c := strings.Split(l, fsep)
		if len(c) != 6 {
			continue
		}
		rows = append(rows, FileSetting{File: c[0], Name: c[1], Setting: c[2], Applied: c[3] == "t", Error: c[4], Context: c[5]})
	}
	return rows, nil
}

// running returns current_setting, pending_restart and the unit of a bare number (pg_settings
// unit: ms, kB, 8kB) of the names.
func (h ConfigApply) running(ctx context.Context, opts map[string]string, names []string) (map[string]string, map[string]bool, map[string]string, error) {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = quote(n)
	}
	out, err := h.asPostgres(ctx, opts, fmt.Sprintf(`SELECT concat_ws(chr(31), name, current_setting(name), pending_restart, coalesce(unit, ''))
FROM pg_settings WHERE name IN (%s);`, strings.Join(q, ",")))
	if err != nil {
		return nil, nil, nil, err
	}
	val, pending, unit := map[string]string{}, map[string]bool{}, map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		c := strings.Split(l, fsep)
		if len(c) == 4 {
			val[c[0]], pending[c[0]], unit[c[0]] = c[1], c[2] == "t", c[3]
		}
	}
	return val, pending, unit, nil
}

func (h ConfigApply) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := h.parse(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return errors.New("PostgreSQL is not managed by the agent on this host")
	}
	opts, err := h.Settings()
	if err != nil {
		return err
	}
	names := sortedKeys(p.Set)
	val, _, _, err := h.running(ctx, opts, names)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	for _, n := range names {
		if _, ok := val[n]; !ok && !strings.Contains(n, ".") {
			return fmt.Errorf("%s is not a PostgreSQL setting on this server", n)
		}
	}
	prog(fmt.Sprintf("%d settings to set in %s", len(p.Set), h.file()), 0.05)
	return nil
}

func (h ConfigApply) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	path := h.file()
	orig, err := os.ReadFile(path)
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	old := ParseConf(string(orig))
	names := sortedKeys(p.Set)
	before, _, _, err := h.running(ctx, opts, names)
	if err != nil {
		return nil, err
	}
	res := api.ConfigApplyResult{Engine: p.Engine, File: path}
	for _, n := range names {
		res.Options = append(res.Options, api.ConfigApplyOption{Name: n, Old: old[n], New: p.Set[n], Running: before[n]})
	}
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }
	putBack := func() error {
		if existed {
			return os.WriteFile(path, orig, 0o644)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	fail := func(cause error) (json.RawMessage, error) {
		if err := putBack(); err != nil {
			return result(), errors.Join(cause, fmt.Errorf("putting %s back: %w", path, err))
		}
		return result(), fmt.Errorf("%w (%s was put back)", cause, path)
	}

	prog("writing "+path, 0.2)
	if err := os.MkdirAll(h.Paths.ConfDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(ConfigApplyText(old, p.Set, j.ID)), 0o644); err != nil {
		return nil, err
	}

	// the server reads the new file without applying it
	rows, err := h.fileSettings(ctx, opts)
	if err != nil {
		return fail(err)
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	chk := CheckFileSettings(rows, path, want)
	if len(chk.bad) > 0 {
		return fail(fmt.Errorf("the server refuses the settings: %s", strings.Join(chk.bad, "; ")))
	}
	if len(chk.hidden) > 0 {
		return fail(fmt.Errorf("%s: remove it there first (ALTER SYSTEM RESET)", strings.Join(chk.hidden, ", ")))
	}
	restart := map[string]bool{}
	for _, n := range chk.restart {
		restart[n] = true
	}
	for i, o := range res.Options {
		res.Options[i].Applied = "live"
		if restart[o.Name] {
			res.Options[i].Applied = "restart"
		}
	}
	if len(chk.restart) > 0 && !p.Restart {
		return fail(fmt.Errorf("%s cannot change without a restart: run again with restart", strings.Join(chk.restart, ", ")))
	}

	if len(chk.restart) > 0 {
		prog("restarting PostgreSQL for "+strings.Join(chk.restart, ", "), 0.6)
		if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
			return h.restartFailed(ctx, opts, putBack, result(), err)
		}
		if err := h.waitReady(ctx, opts); err != nil {
			return h.restartFailed(ctx, opts, putBack, result(), err)
		}
		res.Restarted = true
	} else {
		prog("pg_reload_conf()", 0.6)
		if _, err := h.asPostgres(ctx, opts, "SELECT pg_reload_conf();"); err != nil {
			return fail(err)
		}
		time.Sleep(time.Second) // the postmaster signals the backends
	}

	prog("checking the running values", 0.9)
	val, pending, unit, err := h.running(ctx, opts, names)
	if err != nil {
		return result(), err
	}
	var wrong []string
	for i, o := range res.Options {
		res.Options[i].Running = val[o.Name]
		switch {
		case pending[o.Name]:
			wrong = append(wrong, o.Name+" waits for a restart")
		case !sameSetting(val[o.Name], withBaseUnit(o.New, unit[o.Name])):
			wrong = append(wrong, fmt.Sprintf("%s runs %q, want %q", o.Name, val[o.Name], o.New))
		}
	}
	if len(wrong) > 0 {
		return result(), fmt.Errorf("written to %s but %s", path, strings.Join(wrong, "; "))
	}
	return result(), nil
}

// restartFailed puts the file back and starts the server with the old settings.
func (h ConfigApply) restartFailed(ctx context.Context, opts map[string]string, putBack func() error, res json.RawMessage, cause error) (json.RawMessage, error) {
	msg := fmt.Sprintf("PostgreSQL did not start with the new settings: %v", cause)
	if err := putBack(); err != nil {
		msg += "; putting " + ConfigApplyFile + " back: " + err.Error()
	} else if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
		msg += "; restarting with the old settings: " + err.Error()
	} else {
		wctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if err := h.waitReady(wctx, opts); err != nil {
			msg += "; PostgreSQL with the old settings: " + err.Error()
		} else {
			msg += "; " + ConfigApplyFile + " was put back and PostgreSQL runs with it"
		}
	}
	return res, errors.New(msg)
}

func (h ConfigApply) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// sameSetting compares current_setting with the wanted value: case, on/off spellings, units
// (128MB = 131072kB, 1s = 1000ms) and spaces after commas do not matter.
func sameSetting(running, want string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), ", ", ","))
		switch s {
		case "1", "true", "yes", "on":
			return "on"
		case "0", "false", "no", "off":
			return "off"
		}
		if v, ok := withUnit(s); ok {
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
		return s
	}
	return norm(running) == norm(want)
}

// withBaseUnit gives a bare number the setting's unit, as the server reads it (500 for
// log_min_duration_statement is 500ms, 1024 for shared_buffers is 1024 8kB pages).
func withBaseUnit(v, unit string) string {
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || unit == "" {
		return v
	}
	mul := 1.0
	if i := strings.IndexFunc(unit, func(r rune) bool { return r < '0' || r > '9' }); i > 0 {
		m, _ := strconv.ParseFloat(unit[:i], 64)
		mul, unit = m, unit[i:]
	}
	return strconv.FormatFloat(n*mul, 'f', -1, 64) + unit
}

// withUnit turns a number with a memory or time unit into bytes or microseconds.
func withUnit(s string) (float64, bool) {
	units := []struct {
		suf string
		mul float64
	}{{"tb", 1 << 40}, {"gb", 1 << 30}, {"mb", 1 << 20}, {"kb", 1 << 10}, {"b", 1},
		{"min", 60e6}, {"ms", 1e3}, {"us", 1}, {"s", 1e6}, {"h", 3600e6}, {"d", 86400e6}}
	for _, u := range units {
		if strings.HasSuffix(s, u.suf) {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, u.suf)), 64)
			return v * u.mul, err == nil
		}
	}
	return 0, false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
