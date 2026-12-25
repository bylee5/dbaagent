package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// ConfigApply is the config_apply job for SQL Server (docs/config-apply.md 9): sp_configure
// options, applied with RECONFIGURE. An option that needs a service restart is refused unless
// the job allows a restart (9.1): then the Windows service restarts, SQL Server Agent stopped
// before it and started again after it when it ran. The virtual settings file of the file
// backup shows the change.
type ConfigApply struct {
	*Engine
	// Services controls the Windows services; nil: no restart.
	Services ServiceControl
	// Wait bounds the wait for SQL Server to take connections after a restart (default 3m).
	Wait time.Duration
}

// ServiceControl is the part of the service manager a restart uses (winpkg.Services).
type ServiceControl interface {
	Control(ctx context.Context, action, unit string) error
	UnitStatus(ctx context.Context, unit string) (active, enabled bool)
}

// agentService is the SQL Server Agent service of an instance's service.
func agentService(sqlService string) string {
	if strings.EqualFold(sqlService, DefaultInstance) {
		return "SQLSERVERAGENT"
	}
	if _, inst, ok := strings.Cut(sqlService, "$"); ok {
		return "SQLAgent$" + inst
	}
	return ""
}

// configBlocked are options that open the server to code from outside or that the agent
// itself switches: refused whatever the role.
var configBlocked = map[string]bool{
	"show advanced options": true, "xp_cmdshell": true, "ole automation procedures": true,
	"ad hoc distributed queries": true, "clr enabled": true, "clr strict security": true,
	"external scripts enabled": true, "cross db ownership chaining": true, "remote admin connections": true,
	"allow polybase export": true, "contained database authentication": true,
}

type sysConfig struct {
	Name                   string
	Value, InUse, Min, Max int64
	Dynamic, Advanced      bool
}

func (h ConfigApply) parse(j api.Job) (api.ConfigApplyParams, map[string]int64, error) {
	var p api.ConfigApplyParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, nil, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMSSQL {
		return p, nil, fmt.Errorf("engine %q: this handler applies mssql settings", p.Engine)
	}
	if len(p.Set) == 0 {
		return p, nil, errors.New("nothing to set")
	}
	vals := map[string]int64{}
	for k, v := range p.Set {
		name := strings.ToLower(strings.TrimSpace(k))
		if name == "" || len(name) > 70 || strings.ContainsAny(name, "'\"[]\n\r;") {
			return p, nil, fmt.Errorf("option %q: an sp_configure name such as cost threshold for parallelism", k)
		}
		if configBlocked[name] {
			return p, nil, fmt.Errorf("option %s cannot be set with config_apply", name)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return p, nil, fmt.Errorf("option %s: %q is not a whole number", name, v)
		}
		if _, dup := vals[name]; dup {
			return p, nil, fmt.Errorf("option %s is given twice", name)
		}
		vals[name] = n
	}
	return p, vals, nil
}

func readConfigs(ctx context.Context, db *sql.DB) (map[string]sysConfig, error) {
	rows, err := db.QueryContext(ctx, `SELECT LOWER(name), CAST(value AS bigint), CAST(value_in_use AS bigint),
  CAST(minimum AS bigint), CAST(maximum AS bigint), is_dynamic, is_advanced FROM sys.configurations`)
	if err != nil {
		return nil, fmt.Errorf("sys.configurations: %w", err)
	}
	defer rows.Close()
	out := map[string]sysConfig{}
	for rows.Next() {
		var c sysConfig
		if err := rows.Scan(&c.Name, &c.Value, &c.InUse, &c.Min, &c.Max, &c.Dynamic, &c.Advanced); err != nil {
			return nil, err
		}
		out[c.Name] = c
	}
	return out, rows.Err()
}

// checkConfigs refuses unknown options, values out of range and, unless restart, options
// that need a restart; it returns the ones that need one.
func checkConfigs(cur map[string]sysConfig, vals map[string]int64, restart bool) (needRestart []string, err error) {
	var bad []string
	for n, v := range vals {
		c, ok := cur[n]
		switch {
		case !ok:
			bad = append(bad, n+" is not an sp_configure option")
		case v < c.Min || v > c.Max:
			bad = append(bad, fmt.Sprintf("%s = %d is outside %d..%d", n, v, c.Min, c.Max))
		case !c.Dynamic && v != c.InUse && !restart:
			bad = append(bad, n+" needs a SQL Server restart: allow it with restart (docs/config-apply.md 9.1)")
		case !c.Dynamic && v != c.InUse:
			needRestart = append(needRestart, n)
		}
	}
	sort.Strings(bad)
	sort.Strings(needRestart)
	if len(bad) > 0 {
		return nil, errors.New(strings.Join(bad, "; "))
	}
	return needRestart, nil
}

// restartable checks that this agent can restart the instance: a Windows service it knows.
func (h ConfigApply) restartable() (Found, error) {
	if h.Services == nil {
		return Found{}, errors.New("restart: the agent restarts SQL Server only as a Windows service")
	}
	f, err := h.Pick()
	if err != nil {
		return f, err
	}
	if f.Service == "" {
		return f, errors.New("restart: no Windows service is known for this instance")
	}
	return f, nil
}

func (h ConfigApply) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, vals, err := h.parse(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return errors.New("SQL Server is not managed by the agent on this host")
	}
	db, err := h.Open(ctx, "master")
	if err != nil {
		return err
	}
	defer db.Close()
	cur, err := readConfigs(ctx, db)
	if err != nil {
		return err
	}
	need, err := checkConfigs(cur, vals, p.Restart)
	if err != nil {
		return err
	}
	if len(need) > 0 {
		f, err := h.restartable()
		if err != nil {
			return err
		}
		prog(fmt.Sprintf("%d options to set with sp_configure; %s restarts for %s", len(vals), f.Service, strings.Join(need, ", ")), 0.05)
		return nil
	}
	prog(fmt.Sprintf("%d options to set with sp_configure", len(vals)), 0.05)
	return nil
}

func (h ConfigApply) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, vals, err := h.parse(j)
	if err != nil {
		return nil, err
	}
	if h.Lock != nil {
		h.Lock.Lock()
		defer h.Lock.Unlock()
	}
	db, err := h.Open(ctx, "master")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	cur, err := readConfigs(ctx, db)
	if err != nil {
		return nil, err
	}
	need, err := checkConfigs(cur, vals, p.Restart)
	if err != nil {
		return nil, err
	}
	var inst Found
	if len(need) > 0 {
		if inst, err = h.restartable(); err != nil {
			return nil, err
		}
	}
	names := make([]string, 0, len(vals))
	for n := range vals {
		names = append(names, n)
	}
	sort.Strings(names)
	res := api.ConfigApplyResult{Engine: p.Engine, File: ConfigFile}
	for _, n := range names {
		c := cur[n]
		applied := "live"
		if slices.Contains(need, n) {
			applied = "restart"
		}
		res.Options = append(res.Options, api.ConfigApplyOption{Name: n, Old: strconv.FormatInt(c.Value, 10),
			New: strconv.FormatInt(vals[n], 10), Running: strconv.FormatInt(c.InUse, 10), Applied: applied})
	}
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }

	// advanced options are hidden from sp_configure until show advanced options is 1
	adv := false
	for _, n := range names {
		adv = adv || cur[n].Advanced
	}
	showAdv := cur["show advanced options"].InUse
	setOpt := func(name string, v int64) error {
		if _, err := db.ExecContext(ctx, "EXEC sp_configure @configname = @p1, @configvalue = @p2",
			sql.Named("p1", name), sql.Named("p2", v)); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, "RECONFIGURE")
		return err
	}
	if adv && showAdv == 0 {
		if err := setOpt("show advanced options", 1); err != nil {
			return nil, fmt.Errorf("show advanced options: %w", err)
		}
		defer func() { _ = setOpt("show advanced options", 0) }()
	}

	for i, n := range names {
		prog("sp_configure "+n, 0.2+0.6*float64(i)/float64(len(names)))
		if err := setOpt(n, vals[n]); err != nil {
			for _, prev := range names[:i] {
				_ = setOpt(prev, cur[prev].Value)
			}
			return result(), fmt.Errorf("sp_configure %s: %w (options set before it were put back)", n, err)
		}
	}

	if len(need) > 0 {
		db.Close()
		if err := h.restart(ctx, inst, prog); err != nil {
			return result(), err
		}
		res.Restarted = true
		if db, err = h.reopen(ctx); err != nil {
			return result(), fmt.Errorf("%s restarted but does not take connections: %w", inst.Service, err)
		}
		defer db.Close()
	}
	prog("checking the values in use", 0.9)
	now, err := readConfigs(ctx, db)
	if err != nil {
		return result(), err
	}
	var wrong []string
	for i, n := range names {
		res.Options[i].Running = strconv.FormatInt(now[n].InUse, 10)
		if now[n].InUse != vals[n] {
			wrong = append(wrong, fmt.Sprintf("%s is %d in use, want %d", n, now[n].InUse, vals[n]))
		}
	}
	if len(wrong) > 0 {
		return result(), errors.New(strings.Join(wrong, "; "))
	}
	return result(), nil
}

func (h ConfigApply) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// restart restarts SQL Server's service: SQL Server Agent depends on it and is stopped first,
// and started again afterwards when it ran.
func (h ConfigApply) restart(ctx context.Context, f Found, prog jobrunner.Progress) error {
	agent := agentService(f.Service)
	agentRan := false
	if agent != "" {
		agentRan, _ = h.Services.UnitStatus(ctx, agent)
	}
	if agentRan {
		prog("stopping "+agent, 0.82)
		if err := h.Services.Control(ctx, "stop", agent); err != nil {
			return fmt.Errorf("stopping %s: %w", agent, err)
		}
	}
	prog("restarting "+f.Service, 0.84)
	err := h.Services.Control(ctx, "restart", f.Service)
	if agentRan {
		prog("starting "+agent, 0.87)
		if aerr := h.Services.Control(ctx, "start", agent); aerr != nil && err == nil {
			err = fmt.Errorf("%s restarted, but %s did not start again: %w", f.Service, agent, aerr)
		}
	}
	if err != nil {
		return fmt.Errorf("restarting %s: %w (the new values are set and take effect at its next start)", f.Service, err)
	}
	return nil
}

// reopen connects again after a restart, while SQL Server recovers its databases.
func (h ConfigApply) reopen(ctx context.Context) (*sql.DB, error) {
	wait := h.Wait
	if wait <= 0 {
		wait = 3 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		db, err := h.Open(ctx, "master")
		if err == nil {
			if err = db.PingContext(ctx); err == nil {
				return db, nil
			}
			db.Close()
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
