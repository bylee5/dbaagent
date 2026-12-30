package logship

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// log_source_check (docs/log-collection.md 7.4): before a remote source is turned on, its collector
// finds the source's streams and reads a sample of each (the last day, a few objects, at most
// checkRows rows a stream) without sending or saving anything. It shows that IAM lets the agent
// list and read, and that the format is understood.

const (
	checkSpan    = 24 * time.Hour   // how far back the sample reads
	checkObjects = 2                // S3 objects a stream
	checkRows    = 2000             // rows a stream; the sample stops there
	checkStreams = 20               // streams sampled; the rest are only counted
	checkStream  = 30 * time.Second // time a stream may take
	checkSample  = 5                // rows a stream keeps for the person who runs the check
	checkText    = 300              // characters of a sample row's text
)

// dryCount is the sink of a check: it counts rows and stops the stream at checkRows.
type dryCount struct {
	mu     sync.Mutex
	rows   int64
	sample []api.LogSampleRow
	cancel context.CancelFunc
}

var errEnough = errors.New("sample complete")

func (*dryCount) Kind() string { return "check" }

func (d *dryCount) Send(_ context.Context, table string, gz []byte) error {
	n := int64(0)
	var b []byte
	if zr, err := gzip.NewReader(bytes.NewReader(gz)); err == nil {
		b, _ = io.ReadAll(zr)
		n = int64(bytes.Count(b, []byte{'\n'}))
	}
	d.mu.Lock()
	d.rows += n
	for len(d.sample) < checkSample && len(b) > 0 {
		var line []byte
		line, b, _ = bytes.Cut(b, []byte{'\n'})
		if r, ok := sampleRow(table, line); ok {
			d.sample = append(d.sample, r)
		}
	}
	full := d.rows >= checkRows
	cancel := d.cancel
	d.mu.Unlock()
	if full && cancel != nil {
		cancel()
	}
	return nil
}

// sampleRow takes the columns a person needs from one JSON row of table.
func sampleRow(table string, line []byte) (api.LogSampleRow, bool) {
	var m struct {
		TS        string            `json:"ts"`
		Host      string            `json:"host"`
		Level     string            `json:"level"`
		Message   string            `json:"message"`
		Query     string            `json:"query"`
		Statement string            `json:"statement"`
		Attrs     map[string]string `json:"attrs"`
	}
	if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &m) != nil {
		return api.LogSampleRow{}, false
	}
	text := m.Message
	for _, t := range []string{m.Query, m.Statement} {
		if text == "" {
			text = t
		}
	}
	if r := []rune(text); len(r) > checkText {
		text = string(r[:checkText]) + "…"
	}
	return api.LogSampleRow{Table: table, TS: m.TS, Host: m.Host, Level: m.Level, Text: text, Attrs: m.Attrs}, true
}

func (d *dryCount) samples() []api.LogSampleRow {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]api.LogSampleRow(nil), d.sample...)
}

func (d *dryCount) count() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rows
}

// CheckSource runs a log_source_check.
func (m *Manager) CheckSource(ctx context.Context, p api.LogSourceCheckParams) api.LogSourceCheckResult {
	rm := newRemoteManager(m, m.o.remote)
	rm.dry, rm.met = true, newMetrics()
	rm.plan = &api.LogRemotePlan{Sources: []api.LogSource{p.Source}, Managed: p.Managed, HostMap: p.HostMap}
	r := &sourceRunner{rm: rm, src: p.Source, streams: map[string]*stream{}}
	found, err := r.discover(ctx)
	if err != nil {
		return api.LogSourceCheckResult{Error: "discovery: " + err.Error()}
	}
	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	res := api.LogSourceCheckResult{OK: true}
	sampled := 0
	for _, k := range keys {
		st := found[k]
		if !st.reading {
			s := st.ship.status()
			res.Streams = append(res.Streams, api.LogSourceCheckStream{Source: k, State: s.State, Error: s.Error})
			continue
		}
		if sampled == checkStreams {
			res.More++
			continue
		}
		sampled++
		res.Streams = append(res.Streams, sampleStream(ctx, rm, st))
	}
	for _, s := range res.Streams {
		if s.State == api.LogStateFailing || s.ParseFailed*10 > s.Rows+s.ParseFailed && s.ParseFailed > 0 {
			res.OK = false
		}
	}
	return res
}

func sampleStream(ctx context.Context, rm *remoteManager, st *stream) api.LogSourceCheckStream {
	sctx, cancel := context.WithTimeout(ctx, checkStream)
	defer cancel()
	st.dry.mu.Lock()
	st.dry.cancel = cancel
	st.dry.mu.Unlock()
	_, err := st.round(sctx, st)
	if err == nil {
		err = st.ship.flush(sctx)
	}
	out := api.LogSourceCheckStream{Source: st.key, State: api.LogStateOK}
	switch {
	case err == nil:
		if s := st.ship.status(); s.State == api.LogStateWaiting && s.Error != "" {
			out.State, out.Error = s.State, s.Error // e.g. no password for the MSSQL audit
		}
	case ctx.Err() != nil:
		out.State, out.Error = api.LogStateFailing, ctx.Err().Error()
	case st.dry.count() >= checkRows:
		// stopped at checkRows: the sample is complete
	case errors.Is(sctx.Err(), context.DeadlineExceeded):
		out.Error = fmt.Sprintf("sample stopped after %s", checkStream)
	default:
		out.State, out.Error = api.LogStateFailing, err.Error()
	}
	out.Rows = st.dry.count()
	out.Sample = st.dry.samples()
	out.ParseFailed = counterValue(rm.met.lines.WithLabelValues(st.key, "parse_failed"))
	return out
}

func counterValue(c interface{ Write(*dto.Metric) error }) int64 {
	var m dto.Metric
	if c.Write(&m) != nil || m.Counter == nil {
		return 0
	}
	return int64(m.Counter.GetValue())
}

// CheckJob is the log_source_check job handler.
type CheckJob struct{ M *Manager }

func (h CheckJob) params(j api.Job) (api.LogSourceCheckParams, error) {
	var p api.LogSourceCheckParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if h.M == nil {
		return p, errors.New("log analysis is off on this agent")
	}
	return p, p.Source.Validate()
}

func (h CheckJob) Precheck(_ context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := h.params(j)
	return err
}

func (h CheckJob) Run(ctx context.Context, j api.Job, _ jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.params(j)
	if err != nil {
		return nil, err
	}
	// the job succeeds when the check ran; result.ok says whether the source may be turned on
	return json.Marshal(h.M.CheckSource(ctx, p))
}

func (CheckJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
