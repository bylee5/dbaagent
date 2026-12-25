package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// ConfigApply is the config_apply job for MySQL (docs/config-apply.md): it sets [mysqld]
// options in my.cnf and applies them with SET GLOBAL, or with a restart when the job allows
// one. The file change is attributed to the job in the file backup history (Hold).
type ConfigApply struct{ *Engine }

var optName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// fileKey is the key the file already uses for an option: the loose- form when the file has
// it (rpmbuilder writes plugin options as loose-server_audit_*), else the plain one.
func fileKey(opts map[string]string, name string) string {
	plain := strings.TrimPrefix(optKey(name), "loose_")
	if _, ok := opts["loose_"+plain]; ok {
		return "loose_" + plain
	}
	if _, ok := opts[plain]; ok {
		return plain
	}
	return optKey(name)
}

// liveName is the system variable of an option.
func liveName(key string) string { return strings.TrimPrefix(optKey(key), "loose_") }

func (h ConfigApply) parse(j api.Job) (api.ConfigApplyParams, error) {
	var p api.ConfigApplyParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMySQL {
		return p, fmt.Errorf("engine %q: config_apply supports mysql", p.Engine)
	}
	if len(p.Set) == 0 {
		return p, errors.New("nothing to set")
	}
	for k, v := range p.Set {
		if !optName.MatchString(optKey(k)) {
			return p, fmt.Errorf("option %q: a-z 0-9 _ -", k)
		}
		if strings.ContainsAny(v, "\n\r#'\\`") {
			return p, fmt.Errorf("option %s: the value may not hold newlines, quotes, backslashes or #", k)
		}
		if blocked(liveName(k)) {
			return p, fmt.Errorf("option %s is managed by the agent and cannot be set with config_apply", k)
		}
	}
	return p, nil
}

// blocked are options other jobs own: paths the agent relies on, and the binlog and GTID
// settings PITR needs (docs/config-apply.md 2).
func blocked(name string) bool {
	switch name {
	case "datadir", "socket", "port", "log_error", "log_bin", "disable_log_bin", "skip_log_bin",
		"gtid_mode", "enforce_gtid_consistency", "server_id", "init_file", "skip_grant_tables", "skip_networking",
		"plugin_load", "plugin_load_add":
		return true
	}
	return false
}

func (h ConfigApply) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := h.parse(j)
	if err != nil {
		return err
	}
	if !h.managed() {
		return errors.New("MySQL is not managed by the agent on this host")
	}
	b, err := os.ReadFile(h.Paths.MyCnf)
	if err != nil {
		return err
	}
	if _, err := EditServer(string(b), p.Set, nil, ""); err != nil {
		return err
	}
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("mysqld: %w", err)
	}
	prog(fmt.Sprintf("%d options to set in %s", len(p.Set), h.Paths.MyCnf), 0.05)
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
	orig, err := os.ReadFile(h.Paths.MyCnf)
	if err != nil {
		return nil, err
	}
	fileOpts := ServerOptions(string(orig))
	set := map[string]string{}
	res := api.ConfigApplyResult{Engine: p.Engine, File: h.Paths.MyCnf}
	names := make([]string, 0, len(p.Set))
	for k := range p.Set {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fk := fileKey(fileOpts, k)
		set[fk] = p.Set[k]
		res.Options = append(res.Options, api.ConfigApplyOption{Name: fk, Old: fileOpts[fk], New: p.Set[k]})
	}
	db, err := h.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	running := func(name string) (string, bool) {
		var n, v string
		if err := db.QueryRowContext(ctx, "SHOW GLOBAL VARIABLES WHERE Variable_name = ?", name).Scan(&n, &v); err != nil {
			return "", false
		}
		return v, true
	}
	for i := range res.Options {
		res.Options[i].Running, _ = running(liveName(res.Options[i].Name))
	}

	prog("writing "+h.Paths.MyCnf, 0.2)
	cnf, err := EditServer(string(orig), set, nil, "dba-agent config_apply "+j.ID)
	if err != nil {
		return nil, err
	}
	if err := writeKeepingOwner(h.Paths.MyCnf, cnf); err != nil {
		return nil, err
	}
	putBack := func(cause error) (json.RawMessage, error) {
		if werr := writeKeepingOwner(h.Paths.MyCnf, string(orig)); werr != nil {
			cause = errors.Join(cause, fmt.Errorf("putting %s back: %w", h.Paths.MyCnf, werr))
		} else {
			cause = fmt.Errorf("%w (%s was put back)", cause, h.Paths.MyCnf)
		}
		b, _ := json.Marshal(res)
		return b, cause
	}

	// live: SET GLOBAL; a variable that is read-only or unknown needs a restart
	var needRestart []string
	for i, o := range res.Options {
		name := liveName(o.Name)
		prog("SET GLOBAL "+name, 0.3+0.4*float64(i)/float64(len(res.Options)))
		if _, err := db.ExecContext(ctx, fmt.Sprintf("SET GLOBAL %s = %s", name, sqlValue(o.New))); err != nil {
			if isReadOnly(err) {
				needRestart = append(needRestart, name)
				res.Options[i].Applied = "restart"
				continue
			}
			// set back what was already changed live
			for _, prev := range res.Options[:i] {
				if prev.Applied == "live" && prev.Running != "" {
					_, _ = db.ExecContext(ctx, fmt.Sprintf("SET GLOBAL %s = %s", liveName(prev.Name), sqlValue(prev.Running)))
				}
			}
			return putBack(fmt.Errorf("SET GLOBAL %s: %w", name, err))
		}
		res.Options[i].Applied = "live"
	}
	if len(needRestart) > 0 {
		if !p.Restart {
			for _, o := range res.Options {
				if o.Applied == "live" && o.Running != "" {
					_, _ = db.ExecContext(ctx, fmt.Sprintf("SET GLOBAL %s = %s", liveName(o.Name), sqlValue(o.Running)))
				}
			}
			return putBack(fmt.Errorf("%s cannot change without a restart: run again with restart", strings.Join(needRestart, ", ")))
		}
		db.Close()
		prog("restarting mysqld for "+strings.Join(needRestart, ", "), 0.75)
		opts, err := h.serverOptions()
		if err != nil {
			return nil, err
		}
		if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
			return h.restartFailed(ctx, orig, res, err)
		}
		if err := h.waitAlive(ctx, opts["socket"], opts["log_error"]); err != nil {
			return h.restartFailed(ctx, orig, res, err)
		}
		if db, err = h.open(); err != nil {
			return nil, err
		}
		defer db.Close()
		res.Restarted = true
	}

	// check what the server runs now
	prog("checking the running values", 0.9)
	var wrong []string
	for i, o := range res.Options {
		v, ok := running(liveName(o.Name))
		res.Options[i].Running = v
		if !ok || !sameValue(v, o.New) {
			wrong = append(wrong, fmt.Sprintf("%s runs %q, want %q", liveName(o.Name), v, o.New))
		}
	}
	b, _ := json.Marshal(res)
	if len(wrong) > 0 {
		return b, fmt.Errorf("written to %s but %s", h.Paths.MyCnf, strings.Join(wrong, "; "))
	}
	return b, nil
}

// restartFailed puts my.cnf back and starts mysqld with it.
func (h ConfigApply) restartFailed(ctx context.Context, orig []byte, res api.ConfigApplyResult, cause error) (json.RawMessage, error) {
	msg := fmt.Sprintf("mysqld did not start with the new settings: %v", cause)
	if err := writeKeepingOwner(h.Paths.MyCnf, string(orig)); err != nil {
		msg += "; putting my.cnf back: " + err.Error()
	} else if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
		msg += "; restarting with the old my.cnf: " + err.Error()
	} else if opts, err := h.serverOptions(); err == nil {
		wctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if err := h.waitAlive(wctx, opts["socket"], opts["log_error"]); err != nil {
			msg += "; mysqld with the old my.cnf: " + err.Error()
		} else {
			msg += "; my.cnf was put back and mysqld runs with it"
		}
	}
	b, _ := json.Marshal(res)
	return b, errors.New(msg)
}

func (h ConfigApply) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// sqlValue quotes a value for SET GLOBAL unless it is a number or a keyword.
func sqlValue(v string) string {
	if regexp.MustCompile(`^(-?[0-9]+(\.[0-9]+)?|ON|OFF|TRUE|FALSE|DEFAULT)$`).MatchString(strings.ToUpper(v)) {
		return v
	}
	return "'" + v + "'"
}

// sameValue compares a running value with the wanted one: ON is 1 and OFF is 0, case and
// spaces after commas do not matter.
func sameValue(running, want string) bool {
	norm := func(s string) string {
		s = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), ", ", ","))
		switch s {
		case "1", "TRUE":
			return "ON"
		case "0", "FALSE":
			return "OFF"
		}
		return s
	}
	if a, err := strconv.ParseFloat(strings.TrimSpace(running), 64); err == nil {
		if b, err := strconv.ParseFloat(strings.TrimSpace(want), 64); err == nil {
			return a == b // long_query_time runs 3.000000
		}
	}
	return norm(running) == norm(want)
}

// isReadOnly: 1238 (read only variable) and 1193 (unknown: a plugin variable before the
// plugin loads) need a restart.
func isReadOnly(err error) bool {
	s := err.Error()
	return strings.Contains(s, "Error 1238") || strings.Contains(s, "Error 1193")
}
