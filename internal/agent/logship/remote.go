package logship

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Remote sources (docs/log-collection.md 3.4-3.6, 4.3, 7): the collector agent reads CloudWatch
// Logs and S3 for every env. Each registered source finds its streams (an instance's log type,
// an EC2 host's group, an uploaded host's log type) and reads them in rounds. Positions are kept
// in logship.db and reported to the controller, which hands them to a new collector (7.3).

const (
	remoteParallel  = 4                // remote rounds at a time (7.3)
	discoverEvery   = 10 * time.Minute // rds, ec2 (7.0)
	uploadDiscover  = time.Minute      // upload (3.5.2)
	cwDefaultEvery  = api.LogDefaultIntervalCW * time.Second
	s3DefaultEvery  = api.LogDefaultIntervalS3 * time.Second
	cwIdleMax       = 5 * time.Minute // idle groups rest up to this (LA30)
	cwLookback      = 5 * time.Minute // late CloudWatch events (7.2)
	cwRatePerSecond = 3               // FilterLogEvents calls a second (LA30)
	remoteLimit     = 5000            // rows a second per stream (4.5)
)

// remoteDeps are what remote readers need from outside; tests replace them.
type remoteDeps struct {
	aws    func(ctx context.Context, region, endpoint string) (aws.Config, error)
	cw     func(cfg aws.Config, endpoint string) cwAPI
	rds    func(cfg aws.Config, endpoint string) rdsAPI
	s3     func(ctx context.Context, cfg s3store.Config) (s3API, error)
	mssql  auditQuerier
	backup s3store.Config // the upload bucket when a source names none
}

func defaultAWS(ctx context.Context, region, _ string) (aws.Config, error) {
	return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
}

// remoteCursor is what every stream's position carries besides its own fields: when it was
// saved, so the newer of the local and the controller's copy wins.
type remoteCursor struct {
	At int64 `json:"at"`
}

// stream is one thing a remote source reads in rounds.
type stream struct {
	key      string // status name: <kind>:<source>/<parts>
	env      api.Env
	ship     *shipper
	every    time.Duration
	idle     time.Duration // the current wait (grows while there is nothing to read)
	idleMax  time.Duration // CloudWatch groups rest up to cwIdleMax (LA30); others keep every
	next     time.Time
	round    func(ctx context.Context, st *stream) (idle bool, err error)
	reading  bool // false for absent, unmapped, skipped streams: reported only
	sig      string
	mu       sync.Mutex
	cursor   json.RawMessage
	saveCur  func(json.RawMessage)
	loadOnce bool
	dry      *dryCount // log_source_check only
}

func (st *stream) getCursor() json.RawMessage {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.cursor
}

// setCursor stores a position after its rows are in ClickHouse (LA5).
func (st *stream) setCursor(v any, now time.Time) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	// stamp the save time into the object
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) == nil {
		m["at"], _ = json.Marshal(now.UnixNano())
		b, _ = json.Marshal(m)
	}
	st.mu.Lock()
	st.cursor = b
	st.mu.Unlock()
	if st.saveCur != nil {
		st.saveCur(b)
	}
}

func (st *stream) status() api.LogSourceStatus {
	s := st.ship.status()
	s.Cursor = st.getCursor()
	return s
}

// remoteManager runs the remote sources of the plan.
type remoteManager struct {
	m    *Manager
	deps remoteDeps
	log  *slog.Logger
	sem  chan struct{}
	cwRL *rateLimiter
	met  *metrics
	dry  bool // a log_source_check: read a sample, send and save nothing (check.go)

	mu      sync.Mutex
	plan    *api.LogRemotePlan
	sources map[string]*sourceRunner
	uploads map[string]uploadHost // hostname → env, engine, from upload keys (3.5.1 step 2)
}

type uploadHost struct {
	env    api.Env
	engine string
}

func newRemoteManager(m *Manager, deps remoteDeps) *remoteManager {
	return &remoteManager{m: m, deps: deps, log: m.o.Log, sem: make(chan struct{}, remoteParallel),
		cwRL: newRateLimiter(time.Second / cwRatePerSecond), met: m.met, sources: map[string]*sourceRunner{}, uploads: map[string]uploadHost{}}
}

// sourceRunner runs one registered source.
type sourceRunner struct {
	rm     *remoteManager
	src    api.LogSource
	sig    string
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	streams map[string]*stream
}

// apply starts, restarts and stops source runners to match the plan; nil stops them all.
func (rm *remoteManager) apply(ctx context.Context, p *api.LogRemotePlan) {
	rm.mu.Lock()
	rm.plan = p
	want := map[string]api.LogSource{}
	if p != nil {
		for _, s := range p.Sources {
			want[s.Name] = s
		}
	}
	var stop []*sourceRunner
	for name, r := range rm.sources {
		if s, ok := want[name]; !ok || sourceSig(s) != r.sig {
			stop = append(stop, r)
			delete(rm.sources, name)
		}
	}
	rm.mu.Unlock()
	for _, r := range stop {
		r.cancel()
		<-r.done
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	for name, s := range want {
		if _, ok := rm.sources[name]; ok {
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		r := &sourceRunner{rm: rm, src: s, sig: sourceSig(s), cancel: cancel, done: make(chan struct{}), streams: map[string]*stream{}}
		rm.sources[name] = r
		go func() {
			defer close(r.done)
			r.run(rctx)
		}()
	}
}

func sourceSig(s api.LogSource) string {
	s.UpdatedAt, s.UpdatedBy, s.Note, s.Collector = time.Time{}, "", "", ""
	b, _ := json.Marshal(s)
	return string(b)
}

func (rm *remoteManager) stopAll() { rm.apply(context.Background(), nil) }

// planCursor is the controller's copy of a stream's position.
func (rm *remoteManager) planCursor(key string) json.RawMessage {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.plan == nil {
		return nil
	}
	return rm.plan.Cursors[key]
}

func (rm *remoteManager) secret(source string) string {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.plan == nil {
		return ""
	}
	return rm.plan.Secrets[source]
}

func (rm *remoteManager) remotePlan() api.LogRemotePlan {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.plan == nil {
		return api.LogRemotePlan{}
	}
	return *rm.plan
}

// status lists every stream's state.
func (rm *remoteManager) status() []api.LogSourceStatus {
	rm.mu.Lock()
	rs := make([]*sourceRunner, 0, len(rm.sources))
	for _, r := range rm.sources {
		rs = append(rs, r)
	}
	rm.mu.Unlock()
	var out []api.LogSourceStatus
	for _, r := range rs {
		r.mu.Lock()
		for _, st := range r.streams {
			out = append(out, st.status())
		}
		r.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

// newestCursor picks the newer of the local and the controller's position (by at).
func newestCursor(local, plan json.RawMessage) json.RawMessage {
	var a, b remoteCursor
	_ = json.Unmarshal(local, &a)
	_ = json.Unmarshal(plan, &b)
	if len(local) > 0 && (len(plan) == 0 || a.At >= b.At) {
		return local
	}
	return plan
}

// newStream makes a stream whose rows go out with env's sink. reading streams get round.
func (r *sourceRunner) newStream(key string, env api.Env, p logparse.Parser, every time.Duration,
	round func(context.Context, *stream) (bool, error)) *stream {
	m := r.rm.m
	st := &stream{key: key, env: env, every: every, round: round, reading: round != nil}
	if r.rm.dry {
		st.dry = &dryCount{}
		st.ship = newShipper(key, p, func() Sink { return st.dry }, r.rm.met, m.o.Log, m.o.now, 0)
		return st
	}
	st.ship = newShipper(key, p, m.sinkFor(env), m.met, m.o.Log, m.o.now, remoteLimit)
	if !st.reading {
		return st
	}
	local, _ := m.store.get("remote:" + key)
	st.cursor = newestCursor(json.RawMessage(local.Cursor), r.rm.planCursor(key))
	st.saveCur = func(b json.RawMessage) {
		if err := m.store.put("remote:"+key, pos{Cursor: string(b)}); err != nil {
			m.o.Log.Warn("log position not saved", "source", key, "err", err)
		}
	}
	return st
}

// reportOnly makes a stream that is only reported: absent, unmapped, skipped (or a type not read).
func (r *sourceRunner) reportOnly(key string, env api.Env, state, why string) *stream {
	st := r.newStream(key, env, nil, 0, nil)
	st.ship.setState(state, why)
	return st
}

// setStreams replaces the runner's streams with found, keeping running ones with the same
// signature (and their memory of what was sent).
func (r *sourceRunner) setStreams(found map[string]*stream) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, st := range found {
		if old, ok := r.streams[k]; ok && old.sig == st.sig && old.reading == st.reading {
			if !st.reading {
				old.ship.setState(st.ship.status().State, st.ship.status().Error)
			}
			found[k] = old
		}
	}
	r.streams = found
}

func (r *sourceRunner) due(now time.Time) []*stream {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*stream
	for _, st := range r.streams {
		if st.reading && !now.Before(st.next) {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].next.Before(out[j].next) })
	return out
}

// run discovers streams on the kind's schedule and reads the due ones.
func (r *sourceRunner) run(ctx context.Context) {
	rm := r.rm
	var lastFind time.Time
	findEvery := discoverEvery
	if r.src.Kind == api.LogKindUpload {
		findEvery = uploadDiscover
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		now := rm.m.o.now()
		if lastFind.IsZero() || now.Sub(lastFind) >= findEvery {
			found, err := r.discover(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				rm.log.Warn("log source discovery failed", "source", r.src.Name, "err", err)
				r.discoveryFailed(err)
				lastFind = now.Add(-findEvery + time.Minute) // try again in a minute
			} else {
				r.setStreams(found)
				lastFind = now
			}
		}
		for _, st := range r.due(now) {
			select {
			case rm.sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			idle, err := st.round(ctx, st)
			<-rm.sem
			if ctx.Err() != nil {
				return
			}
			r.after(st, idle, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// after sets when a stream reads next: idle streams wait longer, up to cwIdleMax (LA30).
func (r *sourceRunner) after(st *stream, idle bool, err error) {
	now := r.rm.m.o.now()
	switch {
	case err != nil:
		st.ship.setState(api.LogStateFailing, err.Error())
		r.rm.log.Warn("log source read failed", "source", st.key, "err", err)
		st.idle = min(max(st.idle*2, st.every), cwIdleMax)
	case idle:
		if st.ship.status().State != api.LogStateOK && st.ship.status().State != api.LogStateStopped {
			st.ship.setState(api.LogStateOK, "")
		}
		st.ship.caughtUp()
		st.idle = min(max(st.idle*2, st.every), max(st.idleMax, st.every))
	default:
		st.idle = st.every
	}
	st.next = now.Add(st.idle)
}

// discoveryFailed marks the source when it cannot list its streams (no streams yet).
func (r *sourceRunner) discoveryFailed(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.streams) == 0 {
		key := api.LogSourceKey(r.src.Kind, r.src.Name)
		st := r.rm.m.newReportShipper(key)
		st.setState(api.LogStateFailing, "discovery: "+err.Error())
		r.streams[key] = &stream{key: key, ship: st}
	}
}

func (r *sourceRunner) discover(ctx context.Context) (map[string]*stream, error) {
	switch r.src.Kind {
	case api.LogKindRDS:
		return r.discoverRDS(ctx)
	case api.LogKindEC2:
		return r.discoverEC2(ctx)
	case api.LogKindUpload:
		return r.discoverUpload(ctx)
	case api.LogKindS3:
		return r.discoverS3(ctx)
	case api.LogKindCloudWatch:
		return r.discoverCW(ctx)
	}
	return nil, fmt.Errorf("unknown kind %q", r.src.Kind)
}

// startTime is where a stream without a position begins: start_at, else now minus the backfill
// (the plan's backfill_hours), else now.
func (r *sourceRunner) startTime() time.Time {
	now := r.rm.m.o.now()
	t := now
	if r.rm.dry {
		t = now.Add(-checkSpan)
		if s := r.src.StartAt; s != nil && s.After(t) {
			t = *s
		}
		return t
	}
	r.rm.m.mu.Lock()
	if p := r.rm.m.plan; p != nil && p.BackfillHours > 0 {
		t = now.Add(-time.Duration(p.BackfillHours) * time.Hour)
	}
	r.rm.m.mu.Unlock()
	if s := r.src.StartAt; s != nil && s.After(t) {
		t = *s
	}
	return t
}

func (r *sourceRunner) awsConfig(ctx context.Context) (aws.Config, error) {
	return r.rm.deps.aws(ctx, r.src.Location.Region, r.src.Location.Endpoint)
}

// interval is the source's read interval or the default.
func (r *sourceRunner) interval(def time.Duration) time.Duration {
	if n := r.src.Location.IntervalSec; n > 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

// rateLimiter spaces calls at least every apart (shared CloudWatch quota, LA30).
type rateLimiter struct {
	mu    sync.Mutex
	every time.Duration
	next  time.Time
}

func newRateLimiter(every time.Duration) *rateLimiter { return &rateLimiter{every: every} }

func (l *rateLimiter) wait(ctx context.Context) error {
	l.mu.Lock()
	now := time.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.every)
	l.mu.Unlock()
	if d := time.Until(at); d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

// managedHost finds a registered server by hostname (lower case).
func managedHost(p api.LogRemotePlan, host string) (api.LogManagedHost, bool) {
	for _, m := range p.Managed {
		if strings.EqualFold(m.Hostname, host) {
			return m, true
		}
	}
	return api.LogManagedHost{}, false
}

func hostMapOf(p api.LogRemotePlan, host string) (api.LogHostMap, bool) {
	for _, h := range p.HostMap {
		if strings.EqualFold(h.Hostname, host) {
			return h, true
		}
	}
	return api.LogHostMap{}, false
}

// localSourceOf is the local source that reads the same lines as a remote format on a managed
// server (skip_managed, LA13); "" when none does.
func localSourceOf(format, engine string) string {
	switch format {
	case logparse.FormatMySQLError, logparse.FormatMySQLSlow, logparse.FormatMySQLGeneral, logparse.FormatMySQLAudit,
		logparse.FormatMongod:
		return format
	case logparse.FormatSyslog:
		return api.LogSrcJournalSystem
	case logparse.FormatMySQLBinlog:
		return api.LogSrcMySQLBinlog
	// Windows servers with dba-agent (docs/windows-mssql.md 7.5)
	case logparse.FormatMSSQLError:
		return api.LogSrcMSSQLError
	case logparse.FormatMSSQLAgent:
		return api.LogSrcMSSQLAgent
	case logparse.FormatMSSQLAudit:
		return api.LogSrcMSSQLAudit
	case logparse.FormatWindowsXML:
		return api.LogSrcEventLog
	}
	return ""
}

// engineFormat is the format of a log type of an engine (3.5.1 {type} aliases, 3.5.2 types).
func engineFormat(typ, engine string) string {
	switch typ {
	case "error":
		switch engine {
		case api.EngineMySQL:
			return logparse.FormatMySQLError
		case api.EngineMongoDB:
			return logparse.FormatMongod
		case api.EnginePostgreSQL:
			return logparse.FormatPostgreSQL
		case api.EngineMSSQL:
			return logparse.FormatMSSQLError
		}
	case "slowquery", "slow":
		switch engine {
		case api.EngineMySQL:
			return logparse.FormatMySQLSlow
		case api.EngineMongoDB:
			return logparse.FormatMongod
		case api.EnginePostgreSQL:
			return logparse.FormatPostgreSQL
		}
	case "general":
		if engine == api.EngineMySQL {
			return logparse.FormatMySQLGeneral
		}
	case "audit":
		if engine == api.EngineMySQL {
			return logparse.FormatMySQLAudit
		}
	case "messages":
		return logparse.FormatSyslog
	case "system", "application", "security":
		return logparse.FormatWindowsXML
	case "agent":
		if engine == api.EngineMSSQL {
			return logparse.FormatMSSQLAgent
		}
	}
	return logparse.FormatText
}

// parserFor builds the parser of a remote stream.
func parserFor(env api.Env, host, engine, name, format, pgPrefix string, managed bool, attrs map[string]string) (logparse.Parser, error) {
	switch {
	case engine == "" && format == logparse.FormatDMSTask:
		engine = "dms" // an AWS DMS task: no DB server of its own
	case engine == "":
		engine = "os"
	}
	return logparse.NewParser(logparse.Source{Env: string(env), Host: host, Engine: engine, Name: name, Format: format,
		Managed: managed, Loc: time.UTC, Attrs: attrs, PGPrefix: pgPrefix})
}
