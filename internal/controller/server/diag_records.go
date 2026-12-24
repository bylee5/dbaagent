package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/diag/parse"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// Where diagnostic captures are kept (docs/diag.md 6, v2.0): ClickHouse, in the env's log
// database. The metadata database keeps only the policies.

// diagRecords keeps captures, their bundles and the rows read from them.
type diagRecords interface {
	// create stores a capture: bundle, rows, then the record the list shows. A capture sent again
	// folds into the first (ReplacingMergeTree).
	create(ctx context.Context, d api.DiagCapture, data []byte, rows parse.BundleRows, expire time.Time) error
	get(ctx context.Context, id string) (api.DiagCapture, error) // store.ErrNotFound
	list(ctx context.Context, f store.DiagFilter) ([]api.DiagCapture, error)
	blob(ctx context.Context, d api.DiagCapture) ([]byte, error) // store.ErrNotFound
	remove(ctx context.Context, d api.DiagCapture) error         // every table
	total(ctx context.Context) (int64, error)                    // bundle bytes of every ok capture
}

// errDiagOff: no ClickHouse is configured, so captures are not kept (docs/diag.md Q9).
var errDiagOff = errors.New("diagnostic captures are not kept: log.clickhouse_url is not set")

// diagStore is where captures are: the one tests set, else ClickHouse when it is configured.
func (s *Server) diagStore() (diagRecords, error) {
	if s.diag.rec != nil {
		return s.diag.rec, nil
	}
	if !s.logOn() {
		return nil, errDiagOff
	}
	return &chDiag{s: s}, nil
}

// UseMemoryDiag keeps captures in memory instead of ClickHouse (tests).
func (s *Server) UseMemoryDiag() { s.diag.rec = &memDiag{blobs: map[string][]byte{}} }

// SeedDiagCapture stores a capture as if its agent had reported it, rows included: demos and
// screen tests (no checks; the store is the one the server uses).
func (s *Server) SeedDiagCapture(ctx context.Context, d api.DiagCapture, data []byte) error {
	rec, err := s.diagStore()
	if err != nil {
		return err
	}
	var rows parse.BundleRows
	if data != nil {
		if rows, err = parse.ReadRows(data, parse.DefaultLimits, d.StartedAt); err != nil {
			return err
		}
	}
	return rec.create(ctx, d, data, rows, s.diagExpire(ctx, d))
}

// diagTables are the tables a capture has rows in; captures last (the list).
var diagTables = []string{"diag_bundles", "diag_sessions", "diag_status", "diag_os", "diag_captures"}

// ---------- ClickHouse ----------

type chDiag struct{ s *Server }

func chTime3(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05.000") }

func gzipLines[T any](rows []T, line func(T) any) ([]byte, error) {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	enc := json.NewEncoder(zw)
	for _, r := range rows {
		if err := enc.Encode(line(r)); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// diagRowChunk is how many rows go in one insert.
const diagRowChunk = 50000

func insertChunks[T any](ctx context.Context, ins func(context.Context, string, string, []byte) error, db, table string, rows []T, line func(T) any) error {
	for i := 0; i < len(rows); i += diagRowChunk {
		gz, err := gzipLines(rows[i:min(i+diagRowChunk, len(rows))], line)
		if err != nil {
			return err
		}
		if err := ins(ctx, db, table, gz); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	return nil
}

func (c *chDiag) db(env api.Env) string { return c.s.cfg.Log.DatabasePrefix + "_" + string(env) }

func (c *chDiag) create(ctx context.Context, d api.DiagCapture, data []byte, rows parse.BundleRows, expire time.Time) error {
	cl, err := c.s.relayClientCtx(ctx)
	if err != nil {
		return err
	}
	db := c.db(d.Env)
	exp := expire.UTC().Format("2006-01-02 15:04:05")
	rec := chTime3(d.RecordedAt)
	if data != nil {
		line, _ := json.Marshal(map[string]any{"capture_id": d.ID, "env": d.Env, "host": d.Hostname, "engine": d.Engine,
			"started_at": chTime3(d.StartedAt), "size": len(data), "sha256": d.SHA256, "data_b64": base64.StdEncoding.EncodeToString(data),
			"recorded_at": rec, "expire_at": exp})
		sql := "INSERT INTO " + db + ".diag_bundles (capture_id, env, host, engine, started_at, size, sha256, data, recorded_at, expire_at) " +
			"SELECT capture_id, env, host, engine, started_at, size, sha256, base64Decode(data_b64), recorded_at, expire_at FROM input(" +
			"'capture_id String, env String, host String, engine String, started_at DateTime64(3, ''UTC''), size UInt64, sha256 String, " +
			"data_b64 String, recorded_at DateTime64(3, ''UTC''), expire_at DateTime(''UTC'')') FORMAT JSONEachRow"
		if err := cl.Write(ctx, sql, nil, line); err != nil {
			return fmt.Errorf("diag_bundles: %w", err)
		}
	}
	base := func(m map[string]any) map[string]any {
		m["capture_id"], m["env"], m["host"], m["engine"], m["expire_at"] = d.ID, d.Env, d.Hostname, d.Engine, exp
		return m
	}
	err = insertChunks(ctx, cl.Insert, db, "diag_sessions", rows.Sessions, func(x parse.Session) any {
		fp := ""
		if x.Query != "" {
			if d.Engine == api.EngineMongoDB {
				fp = logparse.MongoFingerprint(json.RawMessage(x.Query))
			} else {
				fp = logparse.Fingerprint(x.Query)
			}
		}
		w := 0
		if x.Waiting {
			w = 1
		}
		attrs := x.Attrs
		if attrs == nil {
			attrs = map[string]string{}
		}
		return base(map[string]any{"ts": chTime3(x.TS), "kind": x.Kind, "sid": x.SID, "user": x.User, "client": x.Client, "db": x.DB,
			"command": x.Command, "state": x.State, "time_sec": x.TimeSec, "waiting": w, "blocking_sid": x.BlockingSID, "plan": x.Plan,
			"query": x.Query, "fingerprint": fp, "digest": logparse.Digest(fp), "norm_ver": logparse.NormVersion, "attrs": attrs})
	})
	if err == nil {
		err = insertChunks(ctx, cl.Insert, db, "diag_status", rows.Status, func(p parse.Point) any {
			return base(map[string]any{"ts": chTime3(p.TS), "name": p.Name, "value": p.Value})
		})
	}
	if err == nil {
		err = insertChunks(ctx, cl.Insert, db, "diag_os", rows.OS, func(p parse.Point) any {
			return base(map[string]any{"ts": chTime3(p.TS), "metric": p.Name, "value": p.Value})
		})
	}
	if err != nil {
		return err
	}
	names, sizes := make([]string, len(d.Files)), make([]int64, len(d.Files))
	for i, f := range d.Files {
		names[i], sizes[i] = f.Name, f.Size
	}
	values := d.Values
	if values == nil {
		values = map[string]float64{}
	}
	nz := func(xs []string) []string {
		if xs == nil {
			return []string{}
		}
		return xs
	}
	gz, err := gzipLines([]int{0}, func(int) any {
		return base(map[string]any{"agent_id": d.AgentID, "trigger_name": d.Trigger, "trigger_values": values, "job_id": d.JobID,
			"status": d.Status, "message": d.Message, "size": d.Size, "sha256": d.SHA256, "files": names, "file_sizes": sizes,
			"dropped": nz(d.Dropped), "errors": nz(d.Errors), "stopped": d.Stopped, "note": d.Note, "started_at": chTime3(d.StartedAt),
			"finished_at": chTime3(d.FinishedAt), "recorded_at": rec})
	})
	if err != nil {
		return err
	}
	if err := cl.Insert(ctx, db, "diag_captures", gz); err != nil {
		return fmt.Errorf("diag_captures: %w", err)
	}
	return nil
}

// chCapture is a diag_captures row as JSONEachRow gives it.
type chCapture struct {
	ID         string             `json:"capture_id"`
	Env        api.Env            `json:"env"`
	Host       string             `json:"host"`
	Engine     string             `json:"engine"`
	AgentID    string             `json:"agent_id"`
	Trigger    string             `json:"trigger_name"`
	Values     map[string]float64 `json:"trigger_values"`
	JobID      string             `json:"job_id"`
	Status     string             `json:"status"`
	Message    string             `json:"message"`
	Size       int64              `json:"size"`
	SHA256     string             `json:"sha256"`
	Files      []string           `json:"files"`
	FileSizes  []int64            `json:"file_sizes"`
	Dropped    []string           `json:"dropped"`
	Errors     []string           `json:"errors"`
	Stopped    string             `json:"stopped"`
	Note       string             `json:"note"`
	StartedAt  string             `json:"started_at"`
	FinishedAt string             `json:"finished_at"`
	RecordedAt string             `json:"recorded_at"`
}

func parseCHTime(s string) time.Time {
	t, _ := time.ParseInLocation("2006-01-02 15:04:05.999999999", s, time.UTC)
	return t
}

func (r chCapture) capture() api.DiagCapture {
	d := api.DiagCapture{ID: r.ID, Env: r.Env, Hostname: r.Host, Engine: r.Engine, AgentID: r.AgentID, Trigger: r.Trigger,
		JobID: r.JobID, Status: r.Status, Message: r.Message, Size: r.Size, SHA256: r.SHA256, Stopped: r.Stopped, Note: r.Note,
		StartedAt: parseCHTime(r.StartedAt), FinishedAt: parseCHTime(r.FinishedAt), RecordedAt: parseCHTime(r.RecordedAt)}
	if len(r.Values) > 0 {
		d.Values = r.Values
	}
	for i, n := range r.Files {
		f := api.DiagFile{Name: n}
		if i < len(r.FileSizes) {
			f.Size = r.FileSizes[i]
		}
		d.Files = append(d.Files, f)
	}
	if len(r.Dropped) > 0 {
		d.Dropped = r.Dropped
	}
	if len(r.Errors) > 0 {
		d.Errors = r.Errors
	}
	return d
}

const diagCaptureCols = `capture_id, env, host, engine, agent_id, trigger_name, trigger_values, job_id, status, message, size, sha256,
	files, file_sizes, dropped, errors, stopped, note, started_at, finished_at, recorded_at`

func (c *chDiag) query(ctx context.Context, where string, params map[string]string, tail string) ([]api.DiagCapture, error) {
	cl, err := c.s.readerClient(ctx)
	if err != nil {
		return nil, err
	}
	sql := "SELECT " + diagCaptureCols + " FROM " + c.s.cfg.Log.DatabasePrefix + "_all.diag_captures WHERE expire_at > now()" + where +
		" ORDER BY recorded_at DESC LIMIT 1 BY capture_id" + tail +
		" SETTINGS output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow"
	body, err := cl.Query(ctx, sql, params)
	if err != nil {
		return nil, err
	}
	var out []api.DiagCapture
	for _, line := range bytes.Split(body, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r chCapture
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, err
		}
		out = append(out, r.capture())
	}
	return out, nil
}

func (c *chDiag) get(ctx context.Context, id string) (api.DiagCapture, error) {
	if !api.DiagCaptureIDRe.MatchString(id) {
		return api.DiagCapture{}, store.ErrNotFound
	}
	list, err := c.query(ctx, " AND capture_id = {id:String}", map[string]string{"id": id}, "")
	if err != nil {
		return api.DiagCapture{}, err
	}
	if len(list) == 0 {
		return api.DiagCapture{}, store.ErrNotFound
	}
	return list[0], nil
}

func (c *chDiag) list(ctx context.Context, f store.DiagFilter) ([]api.DiagCapture, error) {
	var where strings.Builder
	p := map[string]string{}
	eq := func(col, name, v string) {
		if v != "" {
			fmt.Fprintf(&where, " AND %s = {%s:String}", col, name)
			p[name] = v
		}
	}
	eq("env", "env", string(f.Env))
	eq("host", "host", f.Hostname)
	eq("engine", "engine", f.Engine)
	eq("trigger_name", "trig", f.Trigger)
	eq("status", "status", f.Status)
	if !f.Since.IsZero() {
		where.WriteString(" AND started_at >= {since:DateTime64(3)}")
		p["since"] = chTime3(f.Since)
	}
	if !f.Until.IsZero() {
		where.WriteString(" AND started_at < {until:DateTime64(3)}")
		p["until"] = chTime3(f.Until)
	}
	limit := f.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	list, err := c.query(ctx, where.String(), p, "")
	if err != nil {
		return nil, err
	}
	sortCaptures(list, f.Oldest)
	if len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func sortCaptures(list []api.DiagCapture, oldest bool) {
	sort.SliceStable(list, func(i, j int) bool {
		if oldest {
			return list[i].StartedAt.Before(list[j].StartedAt)
		}
		return list[i].StartedAt.After(list[j].StartedAt)
	})
}

func (c *chDiag) blob(ctx context.Context, d api.DiagCapture) ([]byte, error) {
	cl, err := c.s.readerClient(ctx)
	if err != nil {
		return nil, err
	}
	body, err := cl.Query(ctx, "SELECT data FROM "+c.db(d.Env)+".diag_bundles WHERE capture_id = {id:String} AND expire_at > now() "+
		"ORDER BY recorded_at DESC LIMIT 1 FORMAT RawBLOB", map[string]string{"id": d.ID})
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, store.ErrNotFound
	}
	return body, nil
}

func (c *chDiag) remove(ctx context.Context, d api.DiagCapture) error {
	cl, err := c.s.relayClientCtx(ctx)
	if err != nil {
		return err
	}
	for _, t := range diagTables { // the list row last: a half-deleted capture is still listed and can be deleted again
		if err := cl.ExecParams(ctx, "DELETE FROM "+c.db(d.Env)+"."+t+" WHERE capture_id = {id:String}", map[string]string{"id": d.ID}); err != nil {
			return fmt.Errorf("%s: %w", t, err)
		}
	}
	return nil
}

func (c *chDiag) total(ctx context.Context) (int64, error) {
	cl, err := c.s.readerClient(ctx)
	if err != nil {
		return 0, err
	}
	body, err := cl.Query(ctx, "SELECT sum(size) FROM (SELECT capture_id, any(size) AS size FROM "+c.s.cfg.Log.DatabasePrefix+
		"_all.diag_captures WHERE status = 'ok' AND expire_at > now() GROUP BY capture_id) FORMAT TabSeparated", nil)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(body)), 10, 64)
}

// ---------- memory (tests) ----------

type memDiag struct {
	mu    sync.Mutex
	caps  []api.DiagCapture
	blobs map[string][]byte
	rows  map[string]parse.BundleRows
}

func (m *memDiag) create(_ context.Context, d api.DiagCapture, data []byte, rows parse.BundleRows, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.caps {
		if c.ID == d.ID {
			return nil
		}
	}
	m.caps = append(m.caps, d)
	if data != nil {
		m.blobs[d.ID] = data
	}
	if m.rows == nil {
		m.rows = map[string]parse.BundleRows{}
	}
	m.rows[d.ID] = rows
	return nil
}

func (m *memDiag) get(_ context.Context, id string) (api.DiagCapture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.caps {
		if c.ID == id {
			return c, nil
		}
	}
	return api.DiagCapture{}, store.ErrNotFound
}

func (m *memDiag) list(_ context.Context, f store.DiagFilter) ([]api.DiagCapture, error) {
	m.mu.Lock()
	var out []api.DiagCapture
	for _, c := range m.caps {
		if (f.Env == "" || c.Env == f.Env) && (f.Hostname == "" || c.Hostname == f.Hostname) && (f.Engine == "" || c.Engine == f.Engine) &&
			(f.Trigger == "" || c.Trigger == f.Trigger) && (f.Status == "" || c.Status == f.Status) &&
			(f.Since.IsZero() || !c.StartedAt.Before(f.Since)) && (f.Until.IsZero() || c.StartedAt.Before(f.Until)) {
			out = append(out, c)
		}
	}
	m.mu.Unlock()
	sortCaptures(out, f.Oldest)
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *memDiag) blob(_ context.Context, d api.DiagCapture) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.blobs[d.ID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return b, nil
}

func (m *memDiag) remove(_ context.Context, d api.DiagCapture) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, c := range m.caps {
		if c.ID == d.ID {
			m.caps = append(m.caps[:i], m.caps[i+1:]...)
			break
		}
	}
	delete(m.blobs, d.ID)
	delete(m.rows, d.ID)
	return nil
}

func (m *memDiag) total(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, c := range m.caps {
		if c.Status == api.DiagOK {
			n += c.Size
		}
	}
	return n, nil
}
