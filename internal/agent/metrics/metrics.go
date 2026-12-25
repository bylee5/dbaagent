// Package metrics serves the agent's /metrics for Prometheus (DESIGN 9.2).
package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics are the agent's own metrics, with the backup and PITR metrics of the engines it
// manages (DESIGN 9.2).
type Metrics struct {
	reg         *prometheus.Registry
	jobs        *prometheus.CounterVec
	connected   prometheus.Gauge
	lastContact prometheus.Gauge
	backupOK    *prometheus.GaugeVec
	backupDur   *prometheus.GaugeVec
	backupBytes *prometheus.GaugeVec
	restoreDur  *prometheus.GaugeVec
	restoreRTO  *prometheus.GaugeVec
	restoreOK   *prometheus.GaugeVec
	cfgChecked  *prometheus.GaugeVec
	cfgChanged  *prometheus.GaugeVec
	diagTotal   *prometheus.CounterVec
	diagLast    *prometheus.GaugeVec
	diagUp      *prometheus.GaugeVec
}

// New registers the agent metrics. certNotAfter reports the client certificate's expiry.
// env and hostname are not labels here: Prometheus adds them from http_sd (DESIGN 9.2), and
// the same labels on the metric would be renamed exported_env/exported_hostname.
func New(version string, certNotAfter func() time.Time) *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		reg: reg,
		jobs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dba_job_total", Help: "Jobs this agent finished, by type and final state.",
		}, []string{"type", "state"}),
		connected: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dba_agent_controller_connected", Help: "1 if the last call to the controller succeeded.",
		}),
		lastContact: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dba_agent_controller_last_contact_timestamp_seconds", Help: "When the controller last answered.",
		}),
	}
	m.backupOK = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_backup_last_success_timestamp_seconds", Help: "When the last successful full backup finished.",
	}, []string{"engine"})
	m.backupDur = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_backup_duration_seconds", Help: "How long the last successful full backup took.",
	}, []string{"engine"})
	m.backupBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_backup_bytes", Help: "Bytes stored in the bucket by the last successful full backup.",
	}, []string{"engine"})
	// restore_test runs on a test server: source is the host whose backup it restored
	m.restoreDur = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_restore_duration_seconds", Help: "How long the last successful restore_test took (restore and checks).",
	}, []string{"engine", "source"})
	m.restoreRTO = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_restore_rto_target_seconds", Help: "The RTO target for the size of the last restored backup (DESIGN 8.1).",
	}, []string{"engine", "source"})
	m.restoreOK = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_restore_last_success_timestamp_seconds", Help: "When the last successful restore_test finished.",
	}, []string{"engine", "source"})
	m.cfgChecked = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_config_last_check_timestamp_seconds", Help: "When the engine configuration file was last compared and recorded (DESIGN 8.2).",
	}, []string{"engine"})
	m.cfgChanged = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_config_last_change_timestamp_seconds", Help: "When a change of the engine configuration file was last found.",
	}, []string{"engine"})
	m.diagTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "dba_diag_captures_total", Help: "Diagnostic captures, by trigger and result (ok, failed, skipped_disk, skipped_limit).",
	}, []string{"engine", "trigger", "result"})
	m.diagLast = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_diag_last_capture_timestamp_seconds", Help: "When the last successful diagnostic capture finished.",
	}, []string{"engine"})
	m.diagUp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dba_diag_trigger_up", Help: "1 while the diagnostic trigger check reads the engine; 0 when it cannot.",
	}, []string{"engine"})
	info := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "dba_agent_info", Help: "Agent build.",
		ConstLabels: prometheus.Labels{"version": version},
	})
	info.Set(1)
	cert := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dba_agent_cert_expiry_timestamp_seconds", Help: "When the agent's client certificate expires.",
	}, func() float64 { return float64(certNotAfter().Unix()) })
	reg.MustRegister(m.jobs, m.connected, m.lastContact, info, cert, m.backupOK, m.backupDur, m.backupBytes,
		m.restoreDur, m.restoreRTO, m.restoreOK, m.cfgChecked, m.cfgChanged,
		m.diagTotal, m.diagLast, m.diagUp,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// JobDone counts a finished job.
func (m *Metrics) JobDone(jobType, state string) { m.jobs.WithLabelValues(jobType, state).Inc() }

// BackupDone records a successful full backup.
func (m *Metrics) BackupDone(engine string, started, finished time.Time, stored int64) {
	m.backupOK.WithLabelValues(engine).Set(float64(finished.Unix()))
	m.backupDur.WithLabelValues(engine).Set(finished.Sub(started).Seconds())
	m.backupBytes.WithLabelValues(engine).Set(float64(stored))
}

// ConfigChecked records a successful config check.
func (m *Metrics) ConfigChecked(engine string, at time.Time) {
	m.cfgChecked.WithLabelValues(engine).Set(float64(at.Unix()))
}

// ConfigOff stops exporting the check and change times of engine: its conf backup is off, so
// no check is expected (DBAConfigCheckStale).
func (m *Metrics) ConfigOff(engine string) {
	m.cfgChecked.DeleteLabelValues(engine)
	m.cfgChanged.DeleteLabelValues(engine)
}

// ConfigChanged records a config change.
func (m *Metrics) ConfigChanged(engine string, at time.Time) {
	m.cfgChanged.WithLabelValues(engine).Set(float64(at.Unix()))
}

// DiagCaptured counts a diagnostic capture.
func (m *Metrics) DiagCaptured(engine, trigger, result string, at time.Time) {
	m.diagTotal.WithLabelValues(engine, trigger, result).Inc()
	if result == "ok" {
		m.diagLast.WithLabelValues(engine).Set(float64(at.Unix()))
	}
}

// DiagTriggerUp records whether the trigger check can read the engine; with the policy off
// (on false) nothing is exported.
func (m *Metrics) DiagTriggerUp(engine string, on, up bool) {
	if !on {
		m.diagUp.DeleteLabelValues(engine)
		return
	}
	v := 0.0
	if up {
		v = 1
	}
	m.diagUp.WithLabelValues(engine).Set(v)
}

// RestoreTested records a successful restore_test of a backup of source.
func (m *Metrics) RestoreTested(engine, source string, took, target time.Duration, finished time.Time) {
	m.restoreDur.WithLabelValues(engine, source).Set(took.Seconds())
	m.restoreRTO.WithLabelValues(engine, source).Set(target.Seconds())
	m.restoreOK.WithLabelValues(engine, source).Set(float64(finished.Unix()))
}

// PITRLag exports dba_pitr_lag_seconds{engine} from lag; nothing is exported while ok is false
// (no binlog or oplog shipping on this host), so the alert does not fire for hosts without PITR.
func (m *Metrics) PITRLag(engine string, lag func() (time.Duration, bool)) {
	m.reg.MustRegister(optionalGauge{
		desc: prometheus.NewDesc("dba_pitr_lag_seconds",
			"Seconds since the backup bucket last held every binary log event (oplog entry) the server had written.",
			nil, prometheus.Labels{"engine": engine}),
		value: func() (float64, bool) { d, ok := lag(); return d.Seconds(), ok },
	})
}

// LogChainBroken exports dba_mssql_log_chain_broken{db} = 1 for each database whose log
// backups the agent stopped because another tool backs up its log (docs/windows-mssql.md 5.2).
func (m *Metrics) LogChainBroken(broken func() map[string]string) {
	m.reg.MustRegister(brokenChains{
		desc: prometheus.NewDesc("dba_mssql_log_chain_broken",
			"1 for a SQL Server database whose log another tool backs up, so the agent's log backups stopped.",
			[]string{"db"}, nil),
		broken: broken,
	})
}

type brokenChains struct {
	desc   *prometheus.Desc
	broken func() map[string]string
}

func (b brokenChains) Describe(ch chan<- *prometheus.Desc) { ch <- b.desc }
func (b brokenChains) Collect(ch chan<- prometheus.Metric) {
	for db := range b.broken() {
		ch <- prometheus.MustNewConstMetric(b.desc, prometheus.GaugeValue, 1, db)
	}
}

type optionalGauge struct {
	desc  *prometheus.Desc
	value func() (float64, bool)
}

func (g optionalGauge) Describe(ch chan<- *prometheus.Desc) { ch <- g.desc }
func (g optionalGauge) Collect(ch chan<- prometheus.Metric) {
	if v, ok := g.value(); ok {
		ch <- prometheus.MustNewConstMetric(g.desc, prometheus.GaugeValue, v)
	}
}

// Contact records the outcome of a controller call.
func (m *Metrics) Contact(ok bool) {
	if ok {
		m.connected.Set(1)
		m.lastContact.SetToCurrentTime()
		return
	}
	m.connected.Set(0)
}

// Listen opens addr (e.g. ":9900") and returns the bound port.
func Listen(addr string) (net.Listener, int, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, 0, err
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}

// Register adds collectors of other packages (log analysis) to /metrics.
func (m *Metrics) Register(cs ...prometheus.Collector) { m.reg.MustRegister(cs...) }

// Serve serves /metrics on ln until ctx is canceled.
func (m *Metrics) Serve(ctx context.Context, ln net.Listener, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("metrics listener stopped", "err", err)
	}
}
