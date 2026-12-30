// Package server is dba-controller's HTTP layer: the mTLS API for agents and the
// unix-socket API for dbactl (DESIGN 3.2, 3.3).
package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/vault"
)

// Server holds the controller's dependencies.
type Server struct {
	cfg     config.Config
	store   store.Store
	ca      *pki.CA
	vault   *vault.Vault
	rekeyMu sync.Mutex
	log     *slog.Logger
	now     func() time.Time
	notify  *notifier
	alerts  notify.Notifier
	// promToken enables the Prometheus listener (cfg.Prometheus.Listen) when set.
	promToken string
	ret       retentionState
	storages  storageCache
	// sourceGrants marks restore jobs whose first source read was audited
	sourceGrants sync.Map
	configSeen   sync.Map  // config change keys already reported (DESIGN 8.2)
	confBatch    confBatch // conf changes by hand gathered for Slack
	web          webState
	pitr         pitrCache
	autoSeen     autoState      // automatic upgrade windows already looked at
	credSeen     credTick       // hosts the periodic credential rotation looked at today
	diag         diagState      // diagnostic captures (diag_store.go)
	relay        relayState     // log relay (log_relay.go)
	logSrcCache  logSourceCache // remote log sources for the relay (log_remote_handlers.go)
	logWatch     *logWatch      // log source alerts (log_watch.go)
	export       exportState    // controller event export (log_export.go)
	reader       readerState    // the log search client (log_query.go)
	authFail     authFailState  // login-failure surge alerts (log_authfail.go)
	summary      summaryState   // alert summaries (log_summary.go)
	system       systemState    // the system status (system.go)
	gate         alertGate      // alert rules and grouping (alert_rules.go)
}

// SetPrometheusToken sets the bearer token of the Prometheus listener.
func (s *Server) SetPrometheusToken(t string) { s.promToken = t }

// SetNotifier sends controller events to n (Slack). The default discards them. A notifier that
// reports its deliveries (notify.Slack) has them recorded in the alert log.
func (s *Server) SetNotifier(n notify.Notifier) {
	s.alerts = n
	if r, ok := n.(interface{ SetOnResult(func(notify.Result)) }); ok {
		r.SetOnResult(s.alertResult)
	}
}

// alert sends an event of kind k (its key for the alert rules, its title for Slack); failures
// and offline agents are critical in prod. In Slack every formatted value is a chip
// (notify.Sprintf).
func (s *Server) alert(env api.Env, sev notify.Severity, k alertKind, format string, args ...any) {
	s.alertHost(env, "", sev, k, format, args...)
}

// alertHost is alert about one server: its alert log row names the host, and a warning or
// critical one is summarized from that host's logs (log_summary.go).
func (s *Server) alertHost(env api.Env, host string, sev notify.Severity, k alertKind, format string, args ...any) {
	s.alertHostAbout(env, host, host, sev, k, format, args...)
}

// alertAbout is alert about one subject (a schedule, a rollout, a log source, a job): the alert
// rules group repeats per subject (DESIGN 9.7).
func (s *Server) alertAbout(env api.Env, subject string, sev notify.Severity, k alertKind, format string, args ...any) {
	s.alertHostAbout(env, "", subject, sev, k, format, args...)
}

// alertHostAbout is alertHost whose repeats are grouped more finely than per server (an engine,
// a job type). One-time results take the job's ID, so they are never grouped.
func (s *Server) alertHostAbout(env api.Env, host, subject string, sev notify.Severity, k alertKind, format string, args ...any) {
	if env == api.EnvProd && sev == notify.Warning {
		sev = notify.Critical
	}
	text, body := notify.Sprintf(format, args...)
	s.sendAlert(notify.Event{Env: env, Host: host, Subject: subject, Severity: sev, Kind: k.Key, Title: k.Title, Text: text, Body: body})
}

// sendAlert hands e to the notifier unless the alert rules hold it back (DESIGN 9.7: recorded
// as muted or grouped, not sent, not summarized).
func (s *Server) sendAlert(e notify.Event) {
	now := s.now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	held, grouped, since := s.gateAlert(ctx, e, now)
	if held == "" && grouped > 0 {
		e = withGrouped(e, grouped, since)
	}
	s.deliverAlert(ctx, e, now, held)
}

// deliverAlert records e in the alert log (DESIGN 9.6) and, unless held names why it is not
// sent, hands it to the notifier. A record that cannot be written is logged; the event is sent
// anyway.
func (s *Server) deliverAlert(ctx context.Context, e notify.Event, now time.Time, held string) {
	rec := api.AlertRecord{At: now, Env: e.Env, Host: e.Host, Kind: e.Kind, Severity: string(e.Severity), Text: e.Text, Status: notify.StatusQueued}
	if _, off := s.alerts.(notify.Nop); off {
		rec.Status = notify.StatusOff
	}
	if held != "" {
		rec.Status = held
	}
	id, err := s.store.AddAlert(ctx, rec)
	if err != nil {
		s.log.Warn("alert log: not recorded", "err", err, "env", e.Env, "text", e.Text)
	}
	if held != "" {
		return
	}
	if err == nil {
		e.ID = id
		s.queueSummary(e, rec.At)
	}
	s.alerts.Notify(e)
}

// alertResult records how a notification's delivery ended.
func (s *Server) alertResult(r notify.Result) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.store.FinishAlert(ctx, r.ID, r.Status, r.Channel, r.Attempts, r.Err, r.At); err != nil {
		s.log.Warn("alert log: result not recorded", "id", r.ID, "status", r.Status, "err", err)
	}
	if r.TS != "" {
		if err := s.store.SetAlertThread(ctx, r.ID, r.ChannelID, r.TS); err != nil {
			s.log.Warn("alert log: thread not recorded", "id", r.ID, "err", err)
		}
	}
}

// New builds a Server. It seeds admin roles from cfg.Admins.
func New(ctx context.Context, cfg config.Config, st store.Store, ca *pki.CA, v *vault.Vault, log *slog.Logger) (*Server, error) {
	s := &Server{cfg: cfg, store: st, ca: ca, vault: v, log: log, now: time.Now, notify: newNotifier(), alerts: notify.Nop{},
		logWatch: newLogWatch(), summary: newSummaryState()}
	s.system.started = s.now()
	if log != nil {
		s.log = slog.New(controllerLogHandler{Handler: log.Handler(), s: s})
	}
	for _, u := range cfg.Admins {
		for _, e := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
			if err := st.SetUserRole(ctx, api.UserRole{User: u, Env: e, Role: api.RoleAdmin}); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

// AgentTLSConfig returns the TLS config of the agent listener. Client certificates are
// optional at the TLS layer (enrollment has none) and required by every other handler.
func (s *Server) AgentTLSConfig() (*tls.Config, error) {
	cert, err := s.ca.ServerCert(s.cfg.ServerNames, 365*24*time.Hour)
	if err != nil {
		return nil, err
	}
	s.system.agentCert.Store(certNotAfter(cert))
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    s.ca.Pool(),
		ClientAuth:   tls.VerifyClientCertIfGiven,
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// Run serves both listeners until ctx is canceled.
func (s *Server) Run(ctx context.Context) error {
	tlsCfg, err := s.AgentTLSConfig()
	if err != nil {
		return err
	}
	agentLn, err := tls.Listen("tcp", s.cfg.AgentListen, tlsCfg)
	if err != nil {
		return err
	}
	opLn, err := s.ListenOperator()
	if err != nil {
		agentLn.Close()
		return err
	}
	if s.cfg.Prometheus.Listen != "" {
		pc, err := s.PrometheusTLSConfig()
		if err != nil {
			return err
		}
		promLn, err := tls.Listen("tcp", s.cfg.Prometheus.Listen, pc)
		if err != nil {
			agentLn.Close()
			opLn.Close()
			return err
		}
		go s.ServePrometheus(ctx, promLn, s.promToken)
	}
	if s.cfg.Web.Listen != "" {
		wc, err := s.WebTLSConfig()
		if err != nil {
			return err
		}
		webLn, err := tls.Listen("tcp", s.cfg.Web.Listen, wc)
		if err != nil {
			agentLn.Close()
			opLn.Close()
			return err
		}
		go s.ServeWeb(ctx, webLn)
	}
	return s.Serve(ctx, agentLn, opLn)
}

// ListenOperator creates the operator unix socket with restricted permissions.
func (s *Server) ListenOperator() (net.Listener, error) {
	p := s.cfg.OperatorSocket
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(p) // stale socket from a previous run
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, err
	}
	if err := restrictSocket(p, s.cfg.OperatorGroup); err != nil {
		ln.Close()
		return nil, fmt.Errorf("operator socket permissions: %w", err)
	}
	return ln, nil
}

// Serve serves on already-open listeners (tests pass their own).
func (s *Server) Serve(ctx context.Context, agentLn, opLn net.Listener) error {
	agentSrv := &http.Server{Handler: s.AgentHandler(), ReadHeaderTimeout: 10 * time.Second}
	opSrv := &http.Server{
		Handler:           s.OperatorHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext:       func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) },
	}
	errc := make(chan error, 2)
	go func() { errc <- agentSrv.Serve(agentLn) }()
	go func() { errc <- opSrv.Serve(opLn) }()
	go s.runScheduler(ctx)
	go s.runMonitor(ctx)
	go s.runRetention(ctx)
	go s.runLogWatch(ctx)
	go s.runLogExport(ctx)
	go s.runAuthFail(ctx)
	go s.runLogSummary(ctx)
	s.log.Info("controller listening", "agent", agentLn.Addr().String(), "operator", opLn.Addr().String())

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("listener stopped", "err", err)
		}
	}
	shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = agentSrv.Shutdown(shCtx)
	_ = opSrv.Shutdown(shCtx)
	return ctx.Err()
}

type connKey struct{}

// ---------- long-poll wakeups ----------

// notifier wakes long-polling agents when a job is created for them.
type notifier struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

func newNotifier() *notifier { return &notifier{ch: map[string]chan struct{}{}} }

// wait returns a channel closed on the next notify for agentID.
func (n *notifier) wait(agentID string) <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.ch[agentID]
	if !ok {
		c = make(chan struct{})
		n.ch[agentID] = c
	}
	return c
}

func (n *notifier) notify(agentID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c, ok := n.ch[agentID]; ok {
		close(c)
		delete(n.ch, agentID)
	}
}

// ---------- helpers ----------

const maxBody = 1 << 20

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, api.ErrorResponse{Error: msg})
}

// storeErr maps store errors to HTTP statuses.
func (s *Server) storeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrTokenInval):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, vault.ErrSealed):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		s.log.Error("store error", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
	}
}

func newID(prefix string, t time.Time) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + t.UTC().Format("20060102T150405") + "-" + hex.EncodeToString(b)
}

// auditVia marks requests made through the web UI: their audit rows carry "via":"web" and the
// client address, so the audit log tells web and dbactl apart (docs/webui.md 3.3).
type auditVia struct {
	Via string
	IP  string
}

type auditViaKey struct{}

func withAuditVia(ctx context.Context, v auditVia) context.Context {
	return context.WithValue(ctx, auditViaKey{}, v)
}

func (s *Server) audit(ctx context.Context, actor, action, target string, env api.Env, params any) {
	raw, _ := json.Marshal(params)
	if v, ok := ctx.Value(auditViaKey{}).(auditVia); ok {
		m := map[string]any{}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &m); err != nil {
				m = map[string]any{"params": json.RawMessage(raw)} // not an object
			}
		}
		m["via"] = v.Via
		if v.IP != "" {
			m["ip"] = v.IP
		}
		raw, _ = json.Marshal(m)
	}
	if err := s.store.AppendAudit(ctx, store.AuditEntry{
		Time: s.now(), Actor: actor, Action: action, Target: target, Env: env, Params: raw,
	}); err != nil {
		s.log.Error("audit write failed", "err", err, "action", action)
	}
}
