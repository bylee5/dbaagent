package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// The log relay (docs/log-collection.md 5.5): agents POST gzip JSONEachRow batches over the agent
// API; the controller checks every row belongs to the agent and inserts the batch into ClickHouse
// as user relay. Nothing is kept on disk: the agent hears success only after ClickHouse has the
// rows, so it moves its position only then (LA5).

type relayState struct {
	mu       sync.Mutex
	sem      chan struct{}
	inflight int64 // body bytes being handled
	client   *clickhouse.Client
	clientAt time.Time
	ca       string
	caRead   bool

	batches, rows, busy, chErrors atomic.Int64
	rejected                      sync.Map // reason → *atomic.Int64
}

func (rs *relayState) reject(reason string) {
	v, _ := rs.rejected.LoadOrStore(reason, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
}

// forget drops the cached client, so a new password is used at once.
func (rs *relayState) forget() {
	rs.mu.Lock()
	rs.client = nil
	rs.mu.Unlock()
}

// caPEM reads log.ca_file once.
func (rs *relayState) caPEM(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.caRead {
		return rs.ca, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	rs.ca, rs.caRead = string(b), true
	return rs.ca, nil
}

// relayClient is the ClickHouse client of user relay, rebuilt every minute so a changed password
// takes effect.
func (s *Server) relayClient(r *http.Request) (*clickhouse.Client, error) {
	return s.relayClientCtx(r.Context())
}

// chUserRelay is the ClickHouse user the controller writes as (tests change it).
var chUserRelay = "relay"

func (s *Server) relayClientCtx(ctx context.Context) (*clickhouse.Client, error) {
	rs := &s.relay
	rs.mu.Lock()
	c, at := rs.client, rs.clientAt
	rs.mu.Unlock()
	if c != nil && s.now().Sub(at) < time.Minute {
		return c, nil
	}
	pw, err := s.logSecret(ctx, logSecretRelay)
	if err != nil {
		return nil, err
	}
	ca, err := rs.caPEM(s.cfg.Log.CAFile)
	if err != nil {
		return nil, err
	}
	c, err = clickhouse.New(s.cfg.Log.ClickHouseURL, chUserRelay, pw, ca)
	if err != nil {
		return nil, err
	}
	rs.mu.Lock()
	rs.client, rs.clientAt = c, s.now()
	rs.mu.Unlock()
	return c, nil
}

// acquire takes a slot for a body of n bytes, or says the relay is full.
func (s *Server) relayAcquire(n int64) bool {
	rs := &s.relay
	rs.mu.Lock()
	if rs.sem == nil {
		rs.sem = make(chan struct{}, s.cfg.Log.Relay.MaxInflight)
	}
	sem := rs.sem
	if rs.inflight+n > int64(s.cfg.Log.Relay.MaxInflightBytes) {
		rs.mu.Unlock()
		return false
	}
	select {
	case sem <- struct{}{}:
	default:
		rs.mu.Unlock()
		return false
	}
	rs.inflight += n
	rs.mu.Unlock()
	return true
}

func (s *Server) relayRelease(n int64) {
	rs := &s.relay
	rs.mu.Lock()
	rs.inflight -= n
	<-rs.sem
	rs.mu.Unlock()
}

// relayRow is what the relay reads of each row to check it.
type relayRow struct {
	Env    string `json:"env"`
	Host   string `json:"host"`
	Source string `json:"source"`
}

// checkRelayBatch reads every row of the gzip body and checks it belongs to the agent (5.5
// step 3). It returns the row count.
// Remote rows (L2) must come from the collector of their source, and the env of a source that
// is not cross-env must be the source's. Every row of a batch has one env: the database's.
func checkRelayBatch(body []byte, a api.Agent, srcs func() (map[string]api.LogSource, error)) (int, api.Env, int, error) {
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return 0, "", http.StatusBadRequest, errors.New("body is not gzip")
	}
	sc := bufio.NewScanner(io.LimitReader(zr, 256<<20))
	sc.Buffer(make([]byte, 64<<10), logparse.MaxRecord*2)
	n := 0
	var env api.Env
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row relayRow
		if err := json.Unmarshal(line, &row); err != nil {
			return n, "", http.StatusBadRequest, fmt.Errorf("row %d: %v", n+1, err)
		}
		if validLogSource(row.Source) {
			switch {
			case row.Env != string(a.Env):
				return n, "", http.StatusForbidden, fmt.Errorf("row %d: env %q, the agent is in %s", n+1, row.Env, a.Env)
			case row.Host != a.Hostname:
				return n, "", http.StatusForbidden, fmt.Errorf("row %d: host %q, the agent is %s", n+1, row.Host, a.Hostname)
			}
		} else {
			kind, name, ok := api.LogRemoteSourceOf(row.Source)
			if !ok {
				return n, "", http.StatusForbidden, fmt.Errorf("row %d: source %q is not a source of this agent", n+1, row.Source)
			}
			m, err := srcs()
			if err != nil {
				return n, "", http.StatusServiceUnavailable, err
			}
			src, found := m[name]
			switch {
			case !found || src.Kind != kind || src.CollectorID != a.ID:
				return n, "", http.StatusForbidden, fmt.Errorf("row %d: this agent does not collect source %q", n+1, name)
			case !api.Env(row.Env).Valid():
				return n, "", http.StatusBadRequest, fmt.Errorf("row %d: env %q", n+1, row.Env)
			case !logCrossEnv(src.Kind) && row.Env != string(src.Env):
				return n, "", http.StatusForbidden, fmt.Errorf("row %d: env %q, source %s is in %s", n+1, row.Env, name, src.Env)
			}
		}
		if env == "" {
			env = api.Env(row.Env)
		} else if string(env) != row.Env {
			return n, "", http.StatusBadRequest, fmt.Errorf("row %d: env %q in a batch of %s: one env per batch", n+1, row.Env, env)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		return n, "", http.StatusBadRequest, fmt.Errorf("reading rows: %v", err)
	}
	if n == 0 {
		return 0, "", http.StatusBadRequest, errors.New("no rows")
	}
	return n, env, 0, nil
}

// handleAgentLogs: POST /v1/agents/{id}/logs/{table}
func (s *Server) handleAgentLogs(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	rs := &s.relay
	table := r.PathValue("table")
	if !s.logOn() {
		rs.reject("off")
		writeErr(w, http.StatusNotFound, "log analysis is off (log.clickhouse_url)")
		return
	}
	if !logparse.IngestTables[table] {
		rs.reject("table")
		writeErr(w, http.StatusNotFound, "unknown table "+table)
		return
	}
	n := r.ContentLength
	switch {
	case n < 0:
		writeErr(w, http.StatusLengthRequired, "Content-Length required")
		return
	case n > api.LogMaxBatch:
		rs.reject("too_large")
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("batch over %d bytes", api.LogMaxBatch))
		return
	}
	if !s.relayAcquire(n) {
		rs.busy.Add(1)
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusServiceUnavailable, "relay busy")
		return
	}
	defer s.relayRelease(n)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.LogMaxBatch))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "reading body: "+err.Error())
		return
	}
	rows, env, code, err := checkRelayBatch(body, a, func() (map[string]api.LogSource, error) { return s.logSources(r.Context()) })
	if err != nil {
		rs.reject(strconv.Itoa(code))
		writeErr(w, code, err.Error())
		return
	}
	c, err := s.relayClient(r)
	if err != nil {
		rs.chErrors.Add(1)
		if errors.Is(err, store.ErrNotFound) {
			s.log.Error("log relay: no password", "secret", logSecretRelay)
			w.Header().Set("Retry-After", "60")
			writeErr(w, http.StatusServiceUnavailable, "the relay has no ClickHouse password (dbactl log secret set "+logSecretRelay+")")
			return
		}
		s.log.Error("log relay: client", "err", err)
		w.Header().Set("Retry-After", "30")
		writeErr(w, http.StatusServiceUnavailable, "relay not ready")
		return
	}
	if err := c.Insert(r.Context(), s.logDatabase(env), table, body); err != nil {
		rs.chErrors.Add(1)
		var ce *clickhouse.Error
		if errors.As(err, &ce) && ce.Permanent() {
			// the agent stops the source and reports it (4.4)
			writeErr(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.log.Warn("log relay: insert", "agent", a.Hostname, "table", table, "err", err)
		w.Header().Set("Retry-After", "10")
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	rs.batches.Add(1)
	rs.rows.Add(int64(rows))
	writeJSON(w, http.StatusOK, api.LogRelayResult{Rows: rows})
}
