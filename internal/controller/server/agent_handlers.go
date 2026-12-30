package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// AgentHandler is the mTLS API (DESIGN 3.2).
func (s *Server) AgentHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/agents/enroll", s.handleEnroll)
	mux.Handle("POST /v1/agents/{id}/cert/renew", s.requireAgent(s.handleRenew))
	mux.Handle("PUT /v1/agents/{id}/secrets/{name}", s.requireAgent(s.handleAgentPutSecret))
	mux.Handle("GET /v1/agents/{id}/secrets/{name}", s.requireAgent(s.handleAgentGetSecret))
	mux.Handle("POST /v1/agents/{id}/heartbeat", s.requireAgent(s.handleHeartbeat))
	mux.Handle("GET /v1/agents/{id}/jobs/next", s.requireAgent(s.handleNextJob))
	mux.Handle("POST /v1/jobs/{job_id}/events", s.requireAgent(s.handleJobEvent))
	mux.Handle("GET /v1/compat", s.requireAgent(s.handleAgentCompat))
	mux.Handle("PUT /v1/agents/{id}/inventory", s.requireAgent(s.handleInventory))
	mux.Handle("POST /v1/agents/{id}/backups", s.requireAgent(s.handleAgentPutBackup))
	mux.Handle("GET /v1/agents/{id}/backup-policy", s.requireAgent(s.handleAgentBackupPolicy))
	mux.Handle("GET /v1/agents/{id}/jobs/{job_id}/source/objects", s.requireAgent(s.handleAgentSourceObjects))
	mux.Handle("GET /v1/agents/{id}/jobs/{job_id}/datadog", s.requireAgent(s.handleAgentDatadog))
	mux.Handle("GET /v1/agents/{id}/jobs/{job_id}/source/url", s.requireAgent(s.handleAgentSourceURL))
	mux.Handle("POST /v1/agents/{id}/config-changes", s.requireAgent(s.handleAgentConfigChange))
	mux.Handle("GET /v1/agents/{id}/conf-policy", s.requireAgent(s.handleAgentConfPolicy))
	mux.Handle("GET /v1/agents/{id}/diag-policy", s.requireAgent(s.handleAgentDiagPolicy))
	mux.Handle("POST /v1/agents/{id}/diag-captures", s.requireAgent(s.handleAgentDiagCapture))
	mux.Handle("GET /v1/agents/{id}/log-plan", s.requireAgent(s.handleAgentLogPlan))
	mux.Handle("POST /v1/agents/{id}/log-status", s.requireAgent(s.handleAgentLogStatus))
	mux.Handle("POST /v1/agents/{id}/logs/{table}", s.requireAgent(s.handleAgentLogs))
	return mux
}

type agentCtxKey struct{}

// requireAgent authenticates the client certificate: it must be signed by our CA (checked by TLS),
// belong to a registered agent, carry that agent's current serial (older certs are revoked on
// re-enrollment), and match the {id} in the path if present. The first request made with a
// renewed (pending) certificate makes it current, which retires the previous one.
func (s *Server) requireAgent(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			writeErr(w, http.StatusUnauthorized, "client certificate required")
			return
		}
		leaf := r.TLS.VerifiedChains[0][0]
		a, err := s.store.GetAgent(r.Context(), leaf.Subject.CommonName)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "unknown agent")
			return
		}
		serial := pki.SerialHex(leaf)
		if serial != a.CertSerial && (a.PendingSerial == "" || serial != a.PendingSerial) {
			writeErr(w, http.StatusUnauthorized, "certificate superseded; re-enroll")
			return
		}
		if serial == a.PendingSerial {
			switch err := s.store.PromoteCert(r.Context(), a.ID, serial); {
			case err == nil:
				s.audit(r.Context(), "agent:"+a.Hostname, "cert.promote", a.ID, a.Env,
					map[string]string{"serial": serial, "previous": a.CertSerial})
			case errors.Is(err, store.ErrConflict): // a concurrent request promoted it first
			default:
				s.storeErr(w, err)
				return
			}
			a.CertSerial, a.CertNotAfter, a.PendingSerial = serial, a.PendingNotAfter, ""
		}
		if id := r.PathValue("id"); id != "" && id != a.ID {
			writeErr(w, http.StatusForbidden, "certificate does not belong to this agent")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), agentCtxKey{}, a)))
	})
}

func agentFrom(r *http.Request) api.Agent { return r.Context().Value(agentCtxKey{}).(api.Agent) }

// TokenHash is how bootstrap tokens are stored.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req api.EnrollRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Token == "" || req.Hostname == "" || req.CSRPEM == "" || !req.Env.Valid() {
		writeErr(w, http.StatusBadRequest, "token, hostname, env and csr_pem are required")
		return
	}
	ctx := r.Context()
	// The token is consumed before the binding check on purpose: a token presented with the
	// wrong hostname/env is burned, so a leaked token cannot be retried against other hosts.
	tok, err := s.store.ConsumeEnrollToken(ctx, TokenHash(req.Token), s.now())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !strings.EqualFold(tok.Hostname, req.Hostname) || tok.Env != req.Env {
		s.audit(ctx, "agent:"+req.Hostname, "enroll.rejected", req.Hostname, req.Env,
			map[string]string{"reason": "token bound to " + tok.Hostname + "/" + string(tok.Env)})
		writeErr(w, http.StatusForbidden, "token is bound to another hostname or env")
		return
	}

	now := s.now()
	a, err := s.store.GetAgentByHostname(ctx, tok.Hostname)
	switch {
	case errors.Is(err, store.ErrNotFound):
		a = api.Agent{ID: newID("a-", now), Hostname: tok.Hostname, EnrolledAt: now}
	case err != nil:
		s.storeErr(w, err)
		return
	}
	a.Env = tok.Env // a host moved between envs gets the env of its newest token

	iss, err := s.ca.SignAgentCSR([]byte(req.CSRPEM), a.ID, string(a.Env), time.Duration(s.cfg.AgentCertValidity))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	serial := iss.Serial
	a.CertSerial, a.CertNotAfter, a.EnrolledAt = serial, iss.NotAfter, now
	a.PendingSerial, a.PendingNotAfter = "", time.Time{}
	if err := s.store.UpsertAgent(ctx, a); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, "agent:"+a.Hostname, "enroll", a.ID, a.Env, map[string]string{"serial": serial, "token_by": tok.CreatedBy})
	s.log.Info("agent enrolled", "agent", a.ID, "host", a.Hostname, "env", a.Env)
	writeJSON(w, http.StatusOK, api.EnrollResponse{AgentID: a.ID, CertPEM: string(iss.CertPEM), CACertPEM: string(s.ca.CertPEM)})
}

// handleRenew issues a certificate for a new key. It is recorded as pending: the current
// certificate keeps working until the agent makes a request with the new one (requireAgent),
// so a response lost in transit or a crash before the agent saves it cannot lock it out.
// Env comes from the agent record, never from the request.
func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request) {
	var req api.RenewCertRequest
	if !readJSON(w, r, &req) {
		return
	}
	a := agentFrom(r)
	cur := pki.SerialHex(r.TLS.VerifiedChains[0][0])
	iss, err := s.ca.SignAgentCSR([]byte(req.CSRPEM), a.ID, string(a.Env), time.Duration(s.cfg.AgentCertValidity))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.SetPendingCert(r.Context(), a.ID, cur, iss.Serial, iss.NotAfter); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), "agent:"+a.Hostname, "cert.renew", a.ID, a.Env,
		map[string]string{"serial": iss.Serial, "previous": cur, "not_after": iss.NotAfter.UTC().Format(time.RFC3339)})
	s.log.Info("agent certificate renewed", "agent", a.ID, "host", a.Hostname, "not_after", iss.NotAfter)
	writeJSON(w, http.StatusOK, api.RenewCertResponse{
		CertPEM: string(iss.CertPEM), CACertPEM: string(s.ca.CertPEM), NotAfter: iss.NotAfter,
	})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req api.HeartbeatRequest
	if !readJSON(w, r, &req) {
		return
	}
	a := agentFrom(r)
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		req.Address = host
	}
	was, err := s.store.TouchAgent(r.Context(), a.ID, req, s.now())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if was != nil {
		s.log.Info("agent back online", "agent", a.ID, "host", a.Hostname, "offline_since", was)
		s.alertAbout(a.Env, a.Hostname, notify.Info, kAgentOnline, "agent가 다시 연결됐습니다.\n서버: %s\n끊긴 시각: %s", a.Hostname, kst(*was))
	}
	writeJSON(w, http.StatusOK, api.HeartbeatResponse{ServerTime: s.now()})
}

const (
	defaultWait = 30 * time.Second
	maxWait     = 60 * time.Second
	// recheck catches jobs whose not_before arrives while the agent is waiting.
	recheck = time.Second
)

// handleNextJob long-polls: 200 with a job, or 204 when wait elapses with nothing due.
func (s *Server) handleNextJob(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	wait := defaultWait
	if v := r.URL.Query().Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			writeErr(w, http.StatusBadRequest, "invalid wait")
			return
		}
		wait = min(d, maxWait)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		woken := s.notify.wait(a.ID) // subscribe before claiming so no notify is missed
		j, err := s.store.ClaimNextJob(r.Context(), a.ID, s.now())
		if err != nil {
			s.storeErr(w, err)
			return
		}
		if j != nil && j.ChangeID != "" {
			if reason := s.changeDenied(r.Context(), *j); reason != "" {
				s.denyChangeStep(r.Context(), *j, reason)
				continue
			}
		}
		if j != nil {
			s.log.Info("job handed out", "job", j.ID, "type", j.Type, "agent", a.ID)
			if j.ChangeID != "" {
				s.settleChange(r.Context(), j.ChangeID) // pending -> running
			}
			writeJSON(w, http.StatusOK, j)
			return
		}
		select {
		case <-woken:
		case <-time.After(recheck):
		case <-deadline.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) handleJobEvent(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var ev api.JobEvent
	if !readJSON(w, r, &ev) {
		return
	}
	ctx := r.Context()
	id := r.PathValue("job_id")
	j, err := s.store.GetJob(ctx, id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if j.AgentID != a.ID {
		writeErr(w, http.StatusForbidden, "job belongs to another agent")
		return
	}
	if ev.Time.IsZero() {
		ev.Time = s.now()
	}
	if ev.State != "" && ev.State != j.State {
		// 409 tells the agent to stop (e.g. the job was canceled meanwhile)
		if j, err = s.store.UpdateJob(ctx, id, store.JobUpdate{
			From: j.State, To: ev.State, Message: ev.Message, Result: ev.Result, Time: ev.Time,
		}); err != nil {
			s.storeErr(w, err)
			return
		}
		s.log.Info("job state", "job", id, "state", j.State, "msg", ev.Message)
		if j.State == api.JobSucceeded && j.Type == policy.JobRestoreTest {
			s.restoreTested(ctx, j)
		}
		if j.State == api.JobSucceeded && j.Type == policy.JobConfDelete {
			s.confDeleted(ctx, j)
		}
		if j.State == api.JobFailed {
			s.switchoverEnded(ctx, j)
		}
		s.pgCredentialsEnded(ctx, j)
		s.mssqlPatchEnded(ctx, j)
		s.mssqlInstallEnded(ctx, j)
		if j.State == api.JobFailed {
			sev := notify.Warning
			if j.Type == policy.JobMajorUpgrade && needsRestore(j.Result) {
				// docs/major-upgrade.md 7: the new major changed the data, only a restore goes back
				sev = notify.Critical
			}
			s.alertHostAbout(j.Env, j.Hostname, j.Hostname+" "+j.Type, sev, kJobFailed, "실행이 실패했습니다.\n서버: %s\n실행: %s (%s)\n원인: %s", j.Hostname, j.ID, j.Type, j.Message)
			if j.RunID != "" {
				s.haltRun(ctx, j)
			}
		}
		if j.ChangeID != "" {
			s.settleChange(ctx, j.ChangeID)
		}
	}
	if err := s.store.AppendJobEvent(ctx, id, ev); err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// haltRun stops a halt_on_failure run after one of its jobs failed: its PENDING jobs are
// canceled, so a bad update does not roll on to the remaining hosts. Errors are logged:
// the job event itself was stored and must be acknowledged.
func (s *Server) haltRun(ctx context.Context, failed api.Job) {
	msg := "halted: job " + failed.ID + " on " + failed.Hostname + " failed"
	n, err := s.store.HaltRun(ctx, failed.RunID, msg, s.now())
	if err != nil {
		s.log.Error("halting schedule run", "run", failed.RunID, "err", err)
		return
	}
	if n > 0 {
		name := failed.ScheduleID
		if sc, err := s.store.GetSchedule(ctx, failed.ScheduleID); err == nil {
			name = sc.Name
		}
		s.alertAbout(failed.Env, name, notify.Warning, kScheduleHalted, "예약 실행을 멈췄습니다.\n예약: %s\n실패한 실행: %s (%s)\n취소한 실행: %d개",
			name, failed.ID, failed.Hostname, n)
		s.log.Info("schedule run halted", "run", failed.RunID, "canceled", n, "failed_job", failed.ID)
		s.audit(ctx, "scheduler", "run.halt", failed.RunID, failed.Env,
			map[string]any{"failed_job": failed.ID, "host": failed.Hostname, "canceled": n})
	}
}

func (s *Server) handleInventory(w http.ResponseWriter, r *http.Request) {
	var inv api.Inventory
	if !readJSON(w, r, &inv) {
		return
	}
	a := agentFrom(r)
	if err := s.store.SetInventory(r.Context(), a.ID, inv, s.now()); err != nil {
		s.storeErr(w, err)
		return
	}
	s.replicationAlerts(a, a.Inventory, &inv)
	s.packageAlerts(r.Context(), a, a.Inventory, &inv)
	w.WriteHeader(http.StatusNoContent)
}

// replicationAlerts compares the replication of each engine with the last inventory and
// alerts on a change (docs/ha.md 4): stopped or unhealthy, lag at or above api.ReplLagWarn,
// and their recoveries. An engine whose replication could not be read is skipped.
func (s *Server) replicationAlerts(a api.Agent, prev, cur *api.Inventory) {
	if prev == nil || cur == nil {
		return
	}
	old := map[string]*api.Replication{}
	for _, in := range prev.Instances {
		old[in.Engine] = in.Replication
	}
	for _, in := range cur.Instances {
		was, now := old[in.Engine], in.Replication
		if was == nil || now == nil {
			continue
		}
		switch p, q := was.Problem(), now.Problem(); {
		case q != "" && q != p:
			s.alertHostAbout(a.Env, a.Hostname, a.Hostname+" "+in.Engine, notify.Warning, kReplicaProblem, "복제에 이상이 있습니다.\n서버: %s (%s)\n내용: %s", a.Hostname, in.Engine, q)
		case q == "" && p != "":
			s.alertHostAbout(a.Env, a.Hostname, a.Hostname+" "+in.Engine, notify.Info, kReplicaRecovered, "복제가 회복됐습니다.\n서버: %s (%s)\n이전 내용: %s", a.Hostname, in.Engine, p)
		}
		lagWas, wasLag := was.Lagging()
		lag, isLag := now.Lagging()
		switch {
		case isLag && !wasLag:
			s.alertHostAbout(a.Env, a.Hostname, a.Hostname+" "+in.Engine, notify.Warning, kReplicaLag, "복제가 늦습니다.\n서버: %s (%s)\n지연: %ds (경고 기준 %ds)", a.Hostname, in.Engine, lag, api.ReplLagWarn)
		case !isLag && wasLag:
			s.alertHostAbout(a.Env, a.Hostname, a.Hostname+" "+in.Engine, notify.Info, kReplicaLagRecovered, "복제 지연이 기준 아래로 돌아왔습니다.\n서버: %s (%s)\n기준: %ds (이전 지연 %ds)", a.Hostname, in.Engine, api.ReplLagWarn, lagWas)
		}
	}
}

// needsRestore reports whether a major_upgrade result says only a restore brings the old
// major back.
func needsRestore(result json.RawMessage) bool {
	var r api.MajorResult
	return json.Unmarshal(result, &r) == nil && r.Restore
}
