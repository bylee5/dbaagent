package server

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// The Prometheus listener (DESIGN 9.2): http_sd targets and the controller's own metrics for
// the monitoring EC2. TLS with the controller's server certificate (Prometheus pins ca.crt) and
// a bearer token; no client certificates, so it is separate from the agent listener.

// SDTypes are the target types of GET /sd/v1/targets?type=...: the agent's /metrics and the
// exporters in the agents' inventories.
func SDTypes() []string {
	t := []string{"agent"}
	for _, e := range catalog.Exporters {
		if !e.Monitor { // datadog-agent sends its own data
			t = append(t, e.Name)
		}
	}
	return t
}

// TargetGroup is one entry of the Prometheus http_sd response.
type TargetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// PrometheusHandler serves /sd/v1/targets and /metrics to callers presenting token.
func (s *Server) PrometheusHandler(token string) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(&ctrlCollector{s: s}, collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sd/v1/targets", s.handleSDTargets)
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			writeErr(w, http.StatusUnauthorized, "bearer token required")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// ServePrometheus serves PrometheusHandler on ln (already TLS) until ctx is canceled.
func (s *Server) ServePrometheus(ctx context.Context, ln net.Listener, token string) {
	srv := &http.Server{Handler: s.PrometheusHandler(token), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	s.log.Info("prometheus listener", "addr", ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.log.Error("prometheus listener stopped", "err", err)
	}
}

// PrometheusTLSConfig is the agent TLS config without client certificates.
func (s *Server) PrometheusTLSConfig() (*tls.Config, error) {
	c, err := s.AgentTLSConfig()
	if err != nil {
		return nil, err
	}
	c = c.Clone()
	c.ClientAuth, c.ClientCAs = tls.NoClientCert, nil
	return c, nil
}

func (s *Server) handleSDTargets(w http.ResponseWriter, r *http.Request) {
	s.system.lastSD.Store(s.now().UnixNano())
	typ := r.URL.Query().Get("type")
	ok := false
	for _, t := range SDTypes() {
		ok = ok || t == typ
	}
	if !ok {
		writeErr(w, http.StatusBadRequest, "type must be one of "+strings.Join(SDTypes(), ", "))
		return
	}
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []TargetGroup{}
	for _, a := range agents {
		port := targetPort(a, typ)
		if port == 0 {
			continue
		}
		host := a.Address
		if host == "" {
			host = a.Hostname
		}
		out = append(out, TargetGroup{
			Targets: []string{net.JoinHostPort(host, strconv.Itoa(port))},
			Labels: map[string]string{
				"instance": a.Hostname, // stable across IP changes; dashboards and alerts use it
				"hostname": a.Hostname,
				"env":      string(a.Env),
				"agent_id": a.ID,
			},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// targetPort is the port of typ on the agent's host per its inventory, or 0.
func targetPort(a api.Agent, typ string) int {
	if a.Inventory == nil {
		return 0
	}
	if typ == "agent" {
		return a.Inventory.MetricsPort
	}
	for _, x := range a.Inventory.Exporters {
		if x.Name == typ {
			if x.Stopped {
				return 0 // stopped on purpose (docs/server-edit.md 4.4): not a target, no alert
			}
			return x.Port // installed: listed even when inactive, so Prometheus reports it down
		}
	}
	return 0
}

// ctrlCollector reads the store on every scrape.
type ctrlCollector struct{ s *Server }

var (
	descAgents = prometheus.NewDesc("dba_controller_agents", "Registered agents by env and status.", []string{"env", "status"}, nil)
	descJobs   = prometheus.NewDesc("dba_controller_jobs", "Jobs not finished yet, by state.", []string{"state"}, nil)
	descInfo   = prometheus.NewDesc("dba_controller_info", "Controller build.", []string{"version"}, nil)
	descUp     = prometheus.NewDesc("dba_controller_store_up", "1 if the metadata store answered this scrape.", nil, nil)
	descRetAt  = prometheus.NewDesc("dba_controller_retention_last_run_timestamp_seconds", "When retention last ran.", nil, nil)
	descRetOK  = prometheus.NewDesc("dba_controller_retention_last_run_success", "1 if the last retention run deleted everything it meant to.", nil, nil)
	descRetDel = prometheus.NewDesc("dba_controller_retention_deleted_total", "Objects retention deleted since the controller started, by kind (backup, binlog, config, diag).", []string{"kind"}, nil)

	// log relay (docs/log-collection.md 5.5)
	descRelayBatches = prometheus.NewDesc("dba_controller_log_relay_batches_total", "Log batches the relay inserted into ClickHouse.", nil, nil)
	descRelayRows    = prometheus.NewDesc("dba_controller_log_relay_rows_total", "Rows the relay inserted into ClickHouse.", nil, nil)
	descRelayBusy    = prometheus.NewDesc("dba_controller_log_relay_busy_total", "Batches answered 503 because the relay was full.", nil, nil)
	descRelayReject  = prometheus.NewDesc("dba_controller_log_relay_rejected_total", "Batches the relay refused, by reason (HTTP code, table, too_large, off).", []string{"reason"}, nil)
	descRelayCHErr   = prometheus.NewDesc("dba_controller_log_relay_clickhouse_errors_total", "Batches the relay could not insert into ClickHouse.", nil, nil)
)

func (c *ctrlCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- descAgents
	ch <- descJobs
	ch <- descInfo
	ch <- descUp
	ch <- descRetAt
	ch <- descRetOK
	ch <- descRetDel
	ch <- descRelayBatches
	ch <- descRelayRows
	ch <- descRelayBusy
	ch <- descRelayReject
	ch <- descRelayCHErr
}

func (c *ctrlCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(descInfo, prometheus.GaugeValue, 1, buildinfo.Version)
	c.s.ret.mu.Lock()
	r := c.s.ret.last
	c.s.ret.mu.Unlock()
	if !r.At.IsZero() {
		ok := 1.0
		if r.Err != "" {
			ok = 0
		}
		ch <- prometheus.MustNewConstMetric(descRetAt, prometheus.GaugeValue, float64(r.At.Unix()))
		ch <- prometheus.MustNewConstMetric(descRetOK, prometheus.GaugeValue, ok)
	}
	ch <- prometheus.MustNewConstMetric(descRetDel, prometheus.CounterValue, float64(r.TotalBackups), "backup")
	ch <- prometheus.MustNewConstMetric(descRetDel, prometheus.CounterValue, float64(r.TotalBinlogs), "binlog")
	ch <- prometheus.MustNewConstMetric(descRetDel, prometheus.CounterValue, float64(r.TotalConfigs), "config")
	ch <- prometheus.MustNewConstMetric(descRetDel, prometheus.CounterValue, float64(r.TotalDiag), "diag")
	rs := &c.s.relay
	ch <- prometheus.MustNewConstMetric(descRelayBatches, prometheus.CounterValue, float64(rs.batches.Load()))
	ch <- prometheus.MustNewConstMetric(descRelayRows, prometheus.CounterValue, float64(rs.rows.Load()))
	ch <- prometheus.MustNewConstMetric(descRelayBusy, prometheus.CounterValue, float64(rs.busy.Load()))
	ch <- prometheus.MustNewConstMetric(descRelayCHErr, prometheus.CounterValue, float64(rs.chErrors.Load()))
	rs.rejected.Range(func(k, v any) bool {
		ch <- prometheus.MustNewConstMetric(descRelayReject, prometheus.CounterValue, float64(v.(*atomic.Int64).Load()), k.(string))
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	up := 1.0
	defer func() { ch <- prometheus.MustNewConstMetric(descUp, prometheus.GaugeValue, up) }()
	agents, err := c.s.store.ListAgents(ctx)
	if err != nil {
		up = 0
		return
	}
	counts := map[[2]string]int{}
	for _, e := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
		counts[[2]string{string(e), "online"}], counts[[2]string{string(e), "offline"}] = 0, 0
	}
	for _, a := range agents {
		st := "online"
		if a.OfflineSince != nil {
			st = "offline"
		}
		counts[[2]string{string(a.Env), st}]++
	}
	for k, n := range counts {
		ch <- prometheus.MustNewConstMetric(descAgents, prometheus.GaugeValue, float64(n), k[0], k[1])
	}
	for _, st := range []api.JobState{api.JobPending, api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck} {
		js, err := c.s.store.ListJobs(ctx, store.JobFilter{State: st, Limit: 100000})
		if err != nil {
			up = 0
			return
		}
		ch <- prometheus.MustNewConstMetric(descJobs, prometheus.GaugeValue, float64(len(js)), string(st))
	}
}
