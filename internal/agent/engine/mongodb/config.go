package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"gopkg.in/yaml.v3"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// ConfigApply is the config_apply job for MongoDB (docs/config-apply.md 8): it sets dotted
// keys in mongod.conf and applies the ones mongod can change while running (setParameter.*,
// operationProfiling.slowOpThresholdMs, systemLog.verbosity) with a command; the others need
// a restart, which the job must allow.
type ConfigApply struct{ *Engine }

// configBlocked are mongod.conf keys (or sections, with a trailing dot) other jobs own: paths,
// the port, the replica set, security (keyFile, authorization), the log the log collection
// reads and the process settings of the package's unit.
var configBlocked = []string{"storage.dbPath", "storage.engine", "net.port", "net.unixDomainSocket.",
	"replication.", "security.", "processManagement.", "systemLog.path", "systemLog.destination",
	"systemLog.logAppend", "systemLog.logRotate", "auditLog.", "sharding."}

func blockedKey(k string) bool {
	for _, b := range configBlocked {
		if k == b || (strings.HasSuffix(b, ".") && strings.HasPrefix(k, b)) || k+"." == b {
			return true
		}
	}
	return false
}

func (h ConfigApply) parse(j api.Job) (api.ConfigApplyParams, error) {
	var p api.ConfigApplyParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Engine != api.EngineMongoDB {
		return p, fmt.Errorf("engine %q: this handler applies mongodb settings", p.Engine)
	}
	if len(p.Set) == 0 {
		return p, errors.New("nothing to set")
	}
	for k, v := range p.Set {
		if !confKeyRE.MatchString(k) || !strings.Contains(k, ".") {
			return p, fmt.Errorf("setting %q: want a dotted mongod.conf key such as setParameter.cursorTimeoutMillis", k)
		}
		if strings.ContainsAny(v, "\n\r#") {
			return p, fmt.Errorf("setting %s: the value may not hold newlines or #", k)
		}
		if blockedKey(k) {
			return p, fmt.Errorf("setting %s is managed by the agent and cannot be set with config_apply", k)
		}
	}
	return p, nil
}

// liveKind says how a key changes on a running mongod: a server parameter, the global slowms,
// the log verbosity, or "" (restart).
func liveKind(k string) (kind, param string) {
	switch {
	case strings.HasPrefix(k, "setParameter.") && strings.Count(k, ".") == 1:
		return "param", strings.TrimPrefix(k, "setParameter.")
	case k == "operationProfiling.slowOpThresholdMs":
		return "slowms", ""
	case k == "systemLog.verbosity":
		return "param", "logLevel"
	}
	return "", ""
}

// typed is a value as YAML reads it from mongod.conf: bool, integer, float or string.
func typed(v string) any {
	switch strings.ToLower(v) {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n >= math.MinInt32 && n <= math.MaxInt32 {
			return int32(n)
		}
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
}

// sameConf compares a value mongod reports with the wanted one (1 = 1.0, true = True).
func sameConf(got any, want string) bool {
	g := strings.TrimSpace(fmt.Sprint(got))
	w := strings.TrimSpace(want)
	if strings.EqualFold(g, w) {
		return true
	}
	a, err1 := strconv.ParseFloat(g, 64)
	b, err2 := strconv.ParseFloat(w, 64)
	return err1 == nil && err2 == nil && a == b
}

// current reads what mongod runs for a key: getParameter, profile -1 or getCmdLineOpts.
func current(ctx context.Context, cl *mongo.Client, key string) (any, bool) {
	kind, param := liveKind(key)
	switch kind {
	case "param":
		var out bson.M
		if err := run(ctx, cl, "admin", bson.D{{Key: "getParameter", Value: 1}, {Key: param, Value: 1}}, &out); err != nil {
			return nil, false
		}
		v, ok := out[param]
		return v, ok
	case "slowms":
		var out bson.M
		if err := run(ctx, cl, "admin", bson.D{{Key: "profile", Value: -1}}, &out); err != nil {
			return nil, false
		}
		v, ok := out["slowms"]
		return v, ok
	}
	var out struct {
		Parsed bson.M `bson:"parsed"`
	}
	if err := run(ctx, cl, "admin", bson.D{{Key: "getCmdLineOpts", Value: 1}}, &out); err != nil {
		return nil, false
	}
	var cur any = map[string]any(out.Parsed)
	for _, p := range strings.Split(key, ".") {
		var m map[string]any
		switch x := cur.(type) {
		case bson.M:
			m = x
		case map[string]any:
			m = x
		case bson.D:
			m = map[string]any{}
			for _, e := range x {
				m[e.Key] = e.Value
			}
		default:
			return nil, false
		}
		v, ok := m[p]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

// setLive applies a value on the running mongod. needRestart is true when mongod says the
// parameter only changes at startup.
func setLive(ctx context.Context, cl *mongo.Client, key, value string) (needRestart bool, err error) {
	kind, param := liveKind(key)
	switch kind {
	case "param":
		err = run(ctx, cl, "admin", bson.D{{Key: "setParameter", Value: 1}, {Key: param, Value: typed(value)}}, nil)
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "runtime") {
			return true, nil
		}
		return false, err
	case "slowms":
		n, perr := strconv.Atoi(value)
		if perr != nil {
			return false, fmt.Errorf("%s: want a number of milliseconds", key)
		}
		return false, run(ctx, cl, "admin", bson.D{{Key: "profile", Value: -1}, {Key: "slowms", Value: n}}, nil)
	}
	return true, nil
}

func (h ConfigApply) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := h.parse(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return errors.New("MongoDB is not managed by the agent on this host")
	}
	b, err := os.ReadFile(h.Paths.Conf)
	if err != nil {
		return err
	}
	if _, err := EditConf(string(b), p.Set, ""); err != nil {
		return err
	}
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	if err := run(ctx, cl, "admin", bsonCmd("ping"), nil); err != nil {
		return fmt.Errorf("mongod: %w", err)
	}
	prog(fmt.Sprintf("%d settings to set in %s", len(p.Set), h.Paths.Conf), 0.05)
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
	orig, err := os.ReadFile(h.Paths.Conf)
	if err != nil {
		return nil, err
	}
	var fileMap map[string]any
	_ = yaml.Unmarshal(orig, &fileMap)
	cl, conf, err := h.admin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = cl.Disconnect(context.WithoutCancel(ctx)) }()

	names := make([]string, 0, len(p.Set))
	for k := range p.Set {
		names = append(names, k)
	}
	sort.Strings(names)
	res := api.ConfigApplyResult{Engine: p.Engine, File: h.Paths.Conf}
	for _, k := range names {
		o := api.ConfigApplyOption{Name: k, New: p.Set[k]}
		if v, ok := lookup(fileMap, k); ok && v != nil {
			o.Old = fmt.Sprint(v)
		}
		if v, ok := current(ctx, cl, k); ok {
			o.Running = fmt.Sprint(v)
		}
		res.Options = append(res.Options, o)
	}
	result := func() json.RawMessage { b, _ := json.Marshal(res); return b }

	prog("writing "+h.Paths.Conf, 0.2)
	text, err := EditConf(string(orig), p.Set, "dba-agent config_apply "+j.ID)
	if err != nil {
		return nil, err
	}
	if err := writeKeepingOwner(h.Paths.Conf, []byte(text)); err != nil {
		return nil, err
	}
	setBack := func() {
		for _, o := range res.Options {
			if o.Applied == "live" && o.Running != "" {
				_, _ = setLive(ctx, cl, o.Name, o.Running)
			}
		}
	}
	fail := func(cause error) (json.RawMessage, error) {
		setBack()
		if werr := writeKeepingOwner(h.Paths.Conf, orig); werr != nil {
			return result(), errors.Join(cause, fmt.Errorf("putting %s back: %w", h.Paths.Conf, werr))
		}
		return result(), fmt.Errorf("%w (%s was put back)", cause, h.Paths.Conf)
	}

	var needRestart []string
	for i, o := range res.Options {
		prog("applying "+o.Name, 0.3+0.4*float64(i)/float64(len(res.Options)))
		restart, err := setLive(ctx, cl, o.Name, o.New)
		if err != nil {
			return fail(fmt.Errorf("%s: %w", o.Name, err))
		}
		if restart {
			needRestart = append(needRestart, o.Name)
			res.Options[i].Applied = "restart"
			continue
		}
		res.Options[i].Applied = "live"
	}
	if len(needRestart) > 0 {
		if !p.Restart {
			return fail(fmt.Errorf("%s cannot change without a restart: run again with restart", strings.Join(needRestart, ", ")))
		}
		_ = cl.Disconnect(context.WithoutCancel(ctx))
		prog("restarting mongod for "+strings.Join(needRestart, ", "), 0.75)
		if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
			return h.restartFailed(ctx, orig, conf, result(), err)
		}
		if err := h.waitAlive(ctx, conf); err != nil {
			return h.restartFailed(ctx, orig, conf, result(), err)
		}
		if cl, _, err = h.admin(); err != nil {
			return result(), err
		}
		res.Restarted = true
	}

	prog("checking the running values", 0.9)
	var wrong []string
	for i, o := range res.Options {
		v, ok := current(ctx, cl, o.Name)
		res.Options[i].Running = fmt.Sprint(v)
		if !ok || !sameConf(v, o.New) {
			wrong = append(wrong, fmt.Sprintf("%s runs %v, want %s", o.Name, v, o.New))
		}
	}
	if len(wrong) > 0 {
		return result(), fmt.Errorf("written to %s but %s", h.Paths.Conf, strings.Join(wrong, "; "))
	}
	return result(), nil
}

// restartFailed puts mongod.conf back and starts mongod with it.
func (h ConfigApply) restartFailed(ctx context.Context, orig []byte, conf serverConf, res json.RawMessage, cause error) (json.RawMessage, error) {
	msg := fmt.Sprintf("mongod did not start with the new settings: %v", cause)
	if err := writeKeepingOwner(h.Paths.Conf, orig); err != nil {
		msg += "; putting mongod.conf back: " + err.Error()
	} else if err := h.Sys.Control(ctx, "restart", Unit); err != nil {
		msg += "; restarting with the old mongod.conf: " + err.Error()
	} else {
		wctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if err := h.waitAlive(wctx, conf); err != nil {
			msg += "; mongod with the old mongod.conf: " + err.Error()
		} else {
			msg += "; mongod.conf was put back and mongod runs with it"
		}
	}
	return res, errors.New(msg)
}

func (h ConfigApply) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
