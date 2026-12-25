// Package logship reads the server's logs and sends them to ClickHouse, through the controller's
// relay or directly (docs/log-collection.md 4).
package logship

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
	"github.com/bylee5/dbaagent/internal/logparse"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// ErrNoEngine means the server has no such engine: its sources are not read.
var ErrNoEngine = errors.New("engine not on this server")

// Client is the part of the controller client logship uses.
type Client interface {
	LogPlan(ctx context.Context) (api.LogPlan, error)
	PostLogStatus(ctx context.Context, rep api.LogStatusReport) error
	RelayClient
}

// Options configure a Manager.
type Options struct {
	Env      api.Env
	Host     string
	StateDir string
	Client   Client
	// Files resolves a local file source to its path (from the engine's configuration file,
	// 3.2). ErrNoEngine when the engine is not on the server.
	Files func(source string) (string, error)
	// Journal says whether systemd's journalctl is there.
	Journal bool
	Log     *slog.Logger
	// Register adds the log metrics to the agent's /metrics.
	Register func(...prometheus.Collector)
	// Backup is agent.yaml's backup bucket: upload sources that name no bucket read it (3.5.2).
	Backup s3store.Config
	// Mongo connects to the local mongod for the oplog source (3.2); the caller's client is
	// disconnected by the reader.
	Mongo func() (*mongo.Client, error)
	// AuditVars reads the MySQL server_audit variables; nil without MySQL (11.2).
	AuditVars func(context.Context) (map[string]string, error)
	// MSSQL opens the SQL Server connection of the XE slow and audit sources; nil without SQL
	// Server (docs/windows-mssql.md 7.2, 7.3). The caller's *sql.DB is kept open.
	MSSQL func(context.Context) (*sql.DB, error)
	// EventLog says whether the Windows event log can be read (7.4).
	EventLog bool
	// PGPrefix is the PostgreSQL server's log_line_prefix, read when the source starts; nil
	// without PostgreSQL (docs/postgresql.md 10).
	PGPrefix func() string
	// PGLocation is the zone of the PostgreSQL log's times (log_timezone); nil means the agent's.
	PGLocation func() *time.Location

	now        func() time.Time
	journalCmd journalCmd
	poll       time.Duration
	retry      time.Duration
	remote     remoteDeps
	oplog      func(context.Context) (oplogAPI, error) // tests
}

// Manager runs one reader per source the plan turns on.
type Manager struct {
	o     Options
	store *posStore
	met   *metrics

	mu      sync.Mutex
	plan    *api.LogPlan
	sink    Sink
	sinkKey string
	running map[string]*running
	remote  *remoteManager
}

type running struct {
	name   string
	key    string // what the reader was started with; a change restarts it
	cancel context.CancelFunc
	done   chan struct{}
	ship   *shipper
}

// New opens logship.db in the state directory.
func New(o Options) (*Manager, error) {
	if o.now == nil {
		o.now = time.Now
	}
	if o.journalCmd == nil {
		o.journalCmd = execJournal
	}
	if o.poll == 0 {
		o.poll = 500 * time.Millisecond
	}
	if o.retry == 0 {
		o.retry = 30 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	st, err := openPosStore(filepath.Join(o.StateDir, "logship.db"))
	if err != nil {
		return nil, err
	}
	m := &Manager{o: o, store: st, met: newMetrics(), running: map[string]*running{}}
	d := &m.o.remote
	if d.aws == nil {
		d.aws = defaultAWS
	}
	if d.cw == nil {
		d.cw = defaultCW
	}
	if d.rds == nil {
		d.rds = defaultRDS
	}
	if d.s3 == nil {
		d.s3 = defaultS3
	}
	if d.backup.Bucket == "" {
		d.backup = o.Backup
	}
	m.remote = newRemoteManager(m, *d)
	if o.Register != nil {
		o.Register(m.met.collectors()...)
	}
	return m, nil
}

// planFile keeps the last plan, without the password, for when the controller is away (4.1).
func (m *Manager) planFile() string { return filepath.Join(m.o.StateDir, "log-plan.json") }

// Run fetches the plan and reports states every minute until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	defer m.store.close()
	m.refresh(ctx)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.stopAll()
			return
		case <-t.C:
			m.refresh(ctx)
			m.report(ctx)
		}
	}
}

func (m *Manager) refresh(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	plan, err := m.o.Client.LogPlan(cctx)
	cancel()
	if err != nil {
		m.mu.Lock()
		have := m.plan != nil
		m.mu.Unlock()
		if have {
			return // keep reading with the plan in hand (LA5)
		}
		b, rerr := os.ReadFile(m.planFile())
		if rerr != nil || json.Unmarshal(b, &plan) != nil {
			return
		}
		m.o.Log.Info("log plan: controller unreachable, using the saved plan", "err", err)
	} else {
		saved := plan
		saved.Sink.Password = ""
		if saved.Remote != nil {
			r := *saved.Remote
			r.Secrets = nil
			saved.Remote = &r
		}
		if b, err := json.Marshal(saved); err == nil {
			_ = writeFileAtomic(m.planFile(), b)
		}
	}
	m.apply(ctx, plan)
}

// apply starts, restarts and stops readers to match plan.
func (m *Manager) apply(ctx context.Context, plan api.LogPlan) {
	m.mu.Lock()
	m.plan = &plan
	m.setSink(plan.Sink)
	want := map[string]string{}
	if plan.Enabled {
		for _, src := range plan.Sources {
			if !m.available(src) {
				continue
			}
			want[src] = startKey(src, plan)
		}
	}
	var stop []*running
	for name, r := range m.running {
		if want[name] != r.key {
			stop = append(stop, r)
			delete(m.running, name)
		}
	}
	m.mu.Unlock()
	for _, r := range stop {
		r.cancel()
		<-r.done
		if r.name == api.LogSrcMSSQLSlow && want[r.name] == "" && m.o.MSSQL != nil {
			// the policy turned slow off: the session the agent made goes too (7.2)
			if db, err := m.o.MSSQL(ctx); err == nil {
				if err := DropXESession(ctx, db); err != nil {
					m.o.Log.Error("log source: dropping the XE session", "session", XESession, "err", err)
				} else {
					m.o.Log.Info("log source: XE session dropped", "session", XESession)
				}
			}
		}
	}
	m.remote.apply(ctx, plan.Remote)
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, key := range want {
		if _, ok := m.running[name]; ok {
			continue
		}
		r, err := m.start(ctx, name, key, plan)
		if err != nil {
			m.o.Log.Error("log source", "source", name, "err", err)
			continue
		}
		m.running[name] = r
	}
}

// startKey holds what a reader is built from.
func startKey(src string, p api.LogPlan) string {
	b, _ := json.Marshal([]int{p.BackfillHours, p.MaxLinesPerSec})
	return src + string(b)
}

func (m *Manager) available(src string) bool {
	switch src {
	case api.LogSrcJournalSystem, api.LogSrcJournalAgent:
		return m.o.Journal
	case api.LogSrcEventLog:
		return m.o.EventLog
	case api.LogSrcMSSQLSlow, api.LogSrcMSSQLAudit:
		if m.o.MSSQL == nil {
			return false
		}
	}
	if m.o.Files == nil {
		return false
	}
	_, err := m.o.Files(src)
	return !errors.Is(err, ErrNoEngine)
}

// limit is the rows per second of a source (4.5): general 2000, others 5000, lower if the policy
// says so.
func limit(src string, policy int) int {
	l := 5000
	if src == api.LogSrcMySQLGeneral {
		l = 2000
	}
	if policy > 0 && policy < l {
		l = policy
	}
	return l
}

func (m *Manager) start(ctx context.Context, name, key string, plan api.LogPlan) (*running, error) {
	engine := api.LogSourceEngine(name)
	if engine == "" {
		engine = "os"
	}
	src := logparse.Source{Env: string(m.o.Env), Host: m.o.Host, Engine: engine, Name: name, Format: logparse.FormatOf(name),
		Managed: true, Loc: time.Local}
	if name == api.LogSrcPostgreSQL && m.o.PGPrefix != nil {
		src.PGPrefix = m.o.PGPrefix()
	}
	if name == api.LogSrcPostgreSQL && m.o.PGLocation != nil {
		src.Loc = m.o.PGLocation()
	}
	var p logparse.Parser
	if name != api.LogSrcMySQLBinlog && name != api.LogSrcMongoOplog {
		var err error
		if p, err = logparse.NewParser(src); err != nil {
			return nil, err
		}
	}
	sh := newShipper(name, p, m.currentSink, m.met, m.o.Log, m.o.now, limit(name, plan.MaxLinesPerSec))
	backfill := time.Duration(plan.BackfillHours) * time.Hour
	var run func(context.Context)
	switch name {
	case api.LogSrcMySQLBinlog:
		b := &binlogSource{shipper: sh, store: m.store, poll: time.Second, retry: m.o.retry,
			index: func() (string, error) { return m.o.Files(name) },
			sum:   &logparse.BinlogSummary{Env: string(m.o.Env), Host: m.o.Host, Source: name, Managed: true}}
		run = b.run
	case api.LogSrcMongoOplog:
		o := &oplogSource{shipper: sh, store: m.store, poll: time.Second, retry: m.o.retry, connect: m.oplogConnect(),
			sum: &logparse.OplogSummary{Env: string(m.o.Env), Host: m.o.Host, Source: name, Managed: true}}
		run = o.run
	case api.LogSrcJournalSystem, api.LogSrcJournalAgent:
		unit := ""
		if name == api.LogSrcJournalAgent {
			unit = "dba-agent.service"
		}
		j := &journalSource{shipper: sh, store: m.store, unit: unit, backfill: backfill, every: 5 * time.Second, cmd: m.o.journalCmd}
		run = j.run
	case api.LogSrcMSSQLSlow, api.LogSrcMSSQLAudit:
		x := &mssqlFileSource{shipper: sh, store: m.store, db: m.o.MSSQL, audit: name == api.LogSrcMSSQLAudit,
			backfill: backfill, poll: 5 * time.Second, retry: m.o.retry}
		run = x.run
	case api.LogSrcEventLog:
		ev := &eventLogSource{shipper: sh, store: m.store, backfill: backfill, poll: 5 * time.Second, retry: m.o.retry}
		run = ev.run
	default:
		f := &fileSource{shipper: sh, store: m.store, framer: logparse.NewFramer(src.Format), backfill: backfill,
			poll: m.o.poll, retry: m.o.retry, path: func() (string, error) { return m.o.Files(name) },
			follow: name == api.LogSrcPostgreSQL}
		run = f.run
	}
	rctx, cancel := context.WithCancel(ctx)
	r := &running{name: name, key: key, cancel: cancel, done: make(chan struct{}), ship: sh}
	go func() {
		defer close(r.done)
		run(rctx)
	}()
	return r, nil
}

func (m *Manager) oplogConnect() func(context.Context) (oplogAPI, error) {
	if m.o.oplog != nil {
		return m.o.oplog
	}
	return mongoOplogConnect(m.o.Mongo)
}

func (m *Manager) stopAll() {
	m.remote.stopAll()
	m.mu.Lock()
	rs := make([]*running, 0, len(m.running))
	for _, r := range m.running {
		rs = append(rs, r)
	}
	m.running = map[string]*running{}
	m.mu.Unlock()
	for _, r := range rs {
		r.cancel()
		<-r.done
	}
}

// setSink builds the sink of the plan; m.mu is held. A batch being sent keeps the old one (5.1).
func (m *Manager) setSink(s api.LogSink) {
	key, _ := json.Marshal(s)
	if string(key) == m.sinkKey && m.sink != nil {
		return
	}
	m.sinkKey = string(key)
	switch {
	case s.Kind == api.LogSinkDirect && s.Password == "":
		why := s.Note
		if why == "" {
			why = "direct sink without a password: waiting for the controller"
		}
		m.sink = noSink{why: why}
	case s.Kind == api.LogSinkDirect:
		ch, err := clickhouse.New(s.URL, s.User, s.Password, s.CAPEM)
		if err != nil {
			m.sink = noSink{why: err.Error()}
			return
		}
		m.sink = DirectSink{CH: ch, Database: s.Database}
	default:
		m.sink = RelaySink{C: m.o.Client}
	}
}

// sinkFor is the sink of rows of env: a direct collector sends each env to its database (LA33).
func (m *Manager) sinkFor(env api.Env) func() Sink {
	return func() Sink {
		s := m.currentSink()
		m.mu.Lock()
		prefix := ""
		if m.plan != nil && m.plan.Remote != nil {
			prefix = m.plan.Remote.DatabasePrefix
		}
		m.mu.Unlock()
		if d, ok := s.(DirectSink); ok && prefix != "" {
			d.Database = prefix + "_" + string(env)
			return d
		}
		return s
	}
}

// newReportShipper is a shipper that only carries a state (a source that cannot list).
func (m *Manager) newReportShipper(name string) *shipper {
	return newShipper(name, nil, m.currentSink, m.met, m.o.Log, m.o.now, 0)
}

func (m *Manager) currentSink() Sink {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sink == nil {
		return noSink{why: "no plan yet"}
	}
	return m.sink
}

// Status is the state of every running source, by name.
func (m *Manager) Status() []api.LogSourceStatus {
	m.mu.Lock()
	names := make([]string, 0, len(m.running))
	for n := range m.running {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make([]api.LogSourceStatus, 0, len(names))
	for _, n := range names {
		out = append(out, m.running[n].ship.status())
	}
	m.mu.Unlock()
	return append(out, m.remote.status()...)
}

func (m *Manager) report(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sts := m.Status()
	if st, ok := m.auditStatus(cctx); ok {
		sts = append(sts, st)
	}
	if err := m.o.Client.PostLogStatus(cctx, api.LogStatusReport{Sources: sts}); err != nil {
		m.o.Log.Debug("log status report", "err", err)
	}
}

// auditStatus reports the server_audit variables while a MySQL log source runs (11.2).
func (m *Manager) auditStatus(ctx context.Context) (api.LogSourceStatus, bool) {
	if m.o.AuditVars == nil {
		return api.LogSourceStatus{}, false
	}
	m.mu.Lock()
	mysql := false
	for n := range m.running {
		mysql = mysql || api.LogSourceEngine(n) == api.EngineMySQL
	}
	m.mu.Unlock()
	if !mysql {
		return api.LogSourceStatus{}, false
	}
	st := api.LogSourceStatus{Source: api.LogSrcMySQLAuditVars, State: api.LogStateOK}
	vars, err := m.o.AuditVars(ctx)
	if err != nil {
		st.State, st.Error = api.LogStateWaiting, err.Error()
		return st, true
	}
	st.Cursor, _ = json.Marshal(vars)
	return st, true
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// metrics are the agent's log metrics (4.6).
type metrics struct {
	lines      *prometheus.CounterVec
	lag        *prometheus.GaugeVec
	sendErrors *prometheus.CounterVec
	gaps       *prometheus.CounterVec
}

func newMetrics() *metrics {
	return &metrics{
		lines: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dba_log_lines_total",
			Help: "Log rows by source and result (sent, truncated, parse_failed, dropped_oversize)."}, []string{"source", "result"}),
		lag: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dba_log_lag_seconds",
			Help: "Seconds between now and the newest row sent; 0 when the source has nothing waiting."}, []string{"source"}),
		sendErrors: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dba_log_send_errors_total",
			Help: "Failed batch sends by source and code."}, []string{"source", "code"}),
		gaps: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dba_log_gap_total",
			Help: "Rotated files not read to the end."}, []string{"source"}),
	}
}

func (m *metrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.lines, m.lag, m.sendErrors, m.gaps}
}
