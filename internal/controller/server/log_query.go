package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// The log search API (docs/log-collection.md 5.4, 9). The controller reads ClickHouse as user
// reader with fixed SQL templates; values travel as query parameters, never in the SQL text.
// Every env the caller may view is read (its own database), unless env narrows it. The prod
// statement bodies (slow query, general and audit query, change statement) go to operators of
// prod only; viewing them is audited as log.view once a day per person and server.

const (
	logQueryTimeout = 30 * time.Second
	logSlowTop      = 20
	logSlowTopMax   = 200
	logGraphRows    = 20000
	logGraphObjects = 7 // the colors of the chart, then "(others)"
)

// ClickHouse accounts of reading and of the event export (6.5); tests use their own.
var chUserReader, chUserEvents = "reader", "events"

type readerState struct {
	mu       sync.Mutex
	client   *clickhouse.Client
	clientAt time.Time
	viewed   map[string]string // user|target → day (KST) of the last log.view audit
}

// readerClient is the ClickHouse client of user reader, rebuilt every minute.
func (s *Server) readerClient(ctx context.Context) (*clickhouse.Client, error) {
	rs := &s.reader
	rs.mu.Lock()
	c, at := rs.client, rs.clientAt
	rs.mu.Unlock()
	if c != nil && s.now().Sub(at) < time.Minute {
		return c, nil
	}
	pw, err := s.logSecret(ctx, logSecretReader)
	if err != nil {
		return nil, err
	}
	ca, err := s.relay.caPEM(s.cfg.Log.CAFile)
	if err != nil {
		return nil, err
	}
	if c, err = clickhouse.New(s.cfg.Log.ClickHouseURL, chUserReader, pw, ca); err != nil {
		return nil, err
	}
	rs.mu.Lock()
	rs.client, rs.clientAt = c, s.now()
	rs.mu.Unlock()
	return c, nil
}

// readerErr writes why a search could not run.
func (s *Server) readerErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusServiceUnavailable, "no ClickHouse password for reading (dbactl log secret set "+logSecretReader+")")
	default:
		s.log.Info("log search", "err", err)
		writeErr(w, http.StatusBadGateway, "ClickHouse: "+err.Error())
	}
}

var reRelTime = regexp.MustCompile(`^-(\d+)([mhd])$`)

// parseLogTime reads -30m, -1h, -7d, RFC 3339 or "2006-01-02 15:04" (KST).
func parseLogTime(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if m := reRelTime.FindStringSubmatch(v); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
		return now.Add(-time.Duration(n) * unit), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04", v, kstZone); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("time %q: -30m, -1h, -7d, RFC 3339 or \"YYYY-MM-DD HH:MM\"", v)
}

// logQuery is what every search takes.
type logQuery struct {
	envs         []api.Env
	host         string
	since, until time.Time
	q            map[string]string // the URL query, for the rest
}

func (lq logQuery) params() map[string]string {
	p := map[string]string{
		"since": lq.since.UTC().Format("2006-01-02 15:04:05.000000"),
		"until": lq.until.UTC().Format("2006-01-02 15:04:05.000000"),
		"host":  lq.host,
	}
	return p
}

// readLogQuery reads env, host, since and until. Since defaults to an hour back and the span is
// at most 31 days.
func (s *Server) readLogQuery(w http.ResponseWriter, r *http.Request) (logQuery, bool) {
	if !s.logOn() {
		writeErr(w, http.StatusNotFound, "log analysis is off (log.clickhouse_url)")
		return logQuery{}, false
	}
	o := opFrom(r)
	q := r.URL.Query()
	now := s.now()
	lq := logQuery{host: strings.TrimSpace(q.Get("host")), q: map[string]string{}}
	for k := range q {
		lq.q[k] = strings.TrimSpace(q.Get(k))
	}
	var err error
	if lq.since, err = parseLogTime(q.Get("since"), now); err == nil {
		lq.until, err = parseLogTime(q.Get("until"), now)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return lq, false
	}
	if lq.until.IsZero() {
		lq.until = now
	}
	if lq.since.IsZero() {
		lq.since = lq.until.Add(-time.Hour)
	}
	if !lq.since.Before(lq.until) || lq.until.Sub(lq.since) > 31*24*time.Hour {
		writeErr(w, http.StatusBadRequest, "since must be before until, at most 31 days apart")
		return lq, false
	}
	if e := api.Env(q.Get("env")); e != "" {
		if !e.Valid() {
			writeErr(w, http.StatusBadRequest, "env: prod, stg or dev")
			return lq, false
		}
		if !o.can(e, api.RoleViewer) {
			writeErr(w, http.StatusForbidden, "no role in "+string(e))
			return lq, false
		}
		lq.envs = []api.Env{e}
	} else {
		for _, e := range allEnvs {
			if o.can(e, api.RoleViewer) {
				lq.envs = append(lq.envs, e)
			}
		}
	}
	if len(lq.envs) == 0 {
		writeErr(w, http.StatusForbidden, "no role in any env")
		return lq, false
	}
	return lq, true
}

// hidden says whether env's statement bodies are kept from o (9).
func hiddenFor(o operator, env api.Env) bool {
	return env == api.EnvProd && !o.can(api.EnvProd, api.RoleOperator)
}

// auditView records that o saw prod statement bodies of host, once a day (KST).
func (s *Server) auditView(r *http.Request, o operator, what, host string) {
	target := host
	if target == "" {
		target = "prod"
	}
	day := s.now().In(kstZone).Format("2006-01-02")
	key := o.User + "|" + target
	s.reader.mu.Lock()
	if s.reader.viewed == nil {
		s.reader.viewed = map[string]string{}
	}
	seen := s.reader.viewed[key] == day
	s.reader.viewed[key] = day
	s.reader.mu.Unlock()
	if !seen {
		s.audit(r.Context(), o.User, "log.view", target, api.EnvProd, map[string]string{"what": what})
	}
}

// chRows runs sql on every env's database (the template's {db} is replaced by a checked
// identifier) and decodes the JSONEachRow rows with each.
func (s *Server) chRows(ctx context.Context, envs []api.Env, sql string, params map[string]string, each func(env api.Env, line []byte) error) error {
	c, err := s.readerClient(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, logQueryTimeout)
	defer cancel()
	for _, env := range envs {
		body, err := c.Query(ctx, strings.ReplaceAll(sql, "{db}", s.logDatabase(env)), params)
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(bytes.NewReader(body))
		sc.Buffer(make([]byte, 64<<10), 4*logparse.MaxStatement)
		for sc.Scan() {
			if len(bytes.TrimSpace(sc.Bytes())) == 0 {
				continue
			}
			if err := each(env, sc.Bytes()); err != nil {
				return err
			}
		}
		if err := sc.Err(); err != nil {
			return err
		}
	}
	return nil
}

// chTime decodes a DateTime64 column.
type chTime = logparse.Time

const hostCond = "({host:String} = '' OR host = {host:String})"

// levelsFrom are the levels at or above a level filter.
func levelsFrom(l string) []string {
	order := []string{"fatal", "error", "warning", "info", "debug"}
	for i, v := range order {
		if v == l {
			return order[:i+1]
		}
	}
	return nil
}

// handleLogSearch: GET /v1/logs/search?env=&host=&source=&since=&until=&q=&level=&before=
func (s *Server) handleLogSearch(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	p := lq.params()
	cond := []string{"ts >= {since:DateTime64(6)}", "ts < {until:DateTime64(6)}", hostCond}
	if v := lq.q["source"]; v != "" {
		p["source"] = v
		cond = append(cond, "source = {source:String}")
	}
	if v := lq.q["q"]; v != "" {
		p["q"] = v
		cond = append(cond, "positionCaseInsensitiveUTF8(message, {q:String}) > 0")
	}
	if v := lq.q["level"]; v != "" {
		ls := levelsFrom(v)
		if ls == nil {
			writeErr(w, http.StatusBadRequest, "level: fatal, error, warning, info or debug")
			return
		}
		p["levels"] = "['" + strings.Join(ls, "','") + "']"
		cond = append(cond, "has({levels:Array(String)}, level)")
	}
	if v := lq.q["before"]; v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "before: RFC 3339")
			return
		}
		p["before"] = t.UTC().Format("2006-01-02 15:04:05.000000")
		cond = append(cond, "ts < {before:DateTime64(6)}")
	}
	sql := `SELECT ts, env, host, source, level, component, code, message, attrs FROM {db}.logs WHERE ` + strings.Join(cond, " AND ") +
		` ORDER BY ts DESC LIMIT ` + strconv.Itoa(api.LogQueryLimit+1) + ` SETTINGS final = 1 FORMAT JSONEachRow`
	var out api.LogQueryResult
	err := s.chRows(r.Context(), lq.envs, sql, p, func(_ api.Env, line []byte) error {
		var row struct {
			TS chTime `json:"ts"`
			api.LogSearchRow
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		row.LogSearchRow.TS = row.TS.Time
		out.Logs = append(out.Logs, row.LogSearchRow)
		return nil
	})
	if err != nil {
		s.readerErr(w, err)
		return
	}
	sort.SliceStable(out.Logs, func(i, j int) bool { return out.Logs[i].TS.After(out.Logs[j].TS) })
	if len(out.Logs) > api.LogQueryLimit {
		out.Logs, out.More = out.Logs[:api.LogQueryLimit], true
	}
	writeJSON(w, http.StatusOK, out)
}

// handleLogSlow: GET /v1/logs/slow?env=&host=&since=&until=&top=&fingerprint= — groups by
// fingerprint, or the queries of one fingerprint.
func (s *Server) handleLogSlow(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	p := lq.params()
	cond := "ts >= {since:DateTime64(6)} AND ts < {until:DateTime64(6)} AND " + hostCond
	var out api.LogQueryResult
	if fp := lq.q["fingerprint"]; fp != "" {
		if _, err := strconv.ParseUint(fp, 10, 64); err != nil {
			writeErr(w, http.StatusBadRequest, "fingerprint: a decimal number")
			return
		}
		p["fp"] = fp
		sql := `SELECT ts, host, user, client, db, duration_ms, lock_ms, rows_sent, rows_examined, query FROM {db}.slow_queries WHERE ` + cond +
			` AND fingerprint = {fp:UInt64} ORDER BY ts DESC LIMIT ` + strconv.Itoa(api.LogQueryLimit+1) + ` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
		shown := false
		err := s.chRows(r.Context(), lq.envs, sql, p, func(env api.Env, line []byte) error {
			var row struct {
				TS chTime `json:"ts"`
				api.LogSlowRow
			}
			if err := json.Unmarshal(line, &row); err != nil {
				return err
			}
			row.LogSlowRow.TS = row.TS.Time
			if hiddenFor(o, env) {
				row.Query, out.Hidden = "", true
			} else if env == api.EnvProd {
				shown = true
			}
			out.SlowRow = append(out.SlowRow, row.LogSlowRow)
			return nil
		})
		if err != nil {
			s.readerErr(w, err)
			return
		}
		sort.SliceStable(out.SlowRow, func(i, j int) bool { return out.SlowRow[i].TS.After(out.SlowRow[j].TS) })
		if len(out.SlowRow) > api.LogQueryLimit {
			out.SlowRow, out.More = out.SlowRow[:api.LogQueryLimit], true
		}
		if shown {
			s.auditView(r, o, "slow", lq.host)
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	top := logSlowTop
	if v := lq.q["top"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > logSlowTopMax {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("top: 1..%d", logSlowTopMax))
			return
		}
		top = n
	}
	// aliases differ from column names: ClickHouse would read an alias in WHERE as the aggregate
	sql := `SELECT toString(fingerprint) AS fp, any(fp_text) AS text, count() AS count, sum(duration_ms) AS total_ms,
		quantile(0.95)(duration_ms) AS p95_ms, min(ts) AS first, max(ts) AS last, any(host) AS any_host, any(db) AS any_db
		FROM {db}.slow_queries WHERE ` + cond + ` GROUP BY fingerprint ORDER BY total_ms DESC LIMIT ` + strconv.Itoa(top) +
		` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
	err := s.chRows(r.Context(), lq.envs, sql, p, func(_ api.Env, line []byte) error {
		var row struct {
			FP    string `json:"fp"`
			First chTime `json:"first"`
			Last  chTime `json:"last"`
			Host  string `json:"any_host"`
			DB    string `json:"any_db"`
			api.LogSlowGroup
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		row.LogSlowGroup.First, row.LogSlowGroup.Last = row.First.Time, row.Last.Time
		row.LogSlowGroup.Fingerprint, row.LogSlowGroup.Host, row.LogSlowGroup.DB = row.FP, row.Host, row.DB
		out.Slow = append(out.Slow, row.LogSlowGroup)
		return nil
	})
	if err != nil {
		s.readerErr(w, err)
		return
	}
	sort.SliceStable(out.Slow, func(i, j int) bool { return out.Slow[i].TotalMS > out.Slow[j].TotalMS })
	if len(out.Slow) > top {
		out.Slow = out.Slow[:top]
	}
	writeJSON(w, http.StatusOK, out)
}

// handleLogQueries: GET /v1/logs/queries?env=&host=&kind=general|audit&user=&op=&db=&client=&since=&until=&before=&group=client|user
func (s *Server) handleLogQueries(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	p := lq.params()
	cond := []string{"ts >= {since:DateTime64(6)}", "ts < {until:DateTime64(6)}", hostCond}
	for _, f := range []struct{ name, col string }{{"kind", "kind"}, {"user", "user"}, {"op", "op"}, {"db", "db"}, {"client", "client"}, {"object", "object"}} {
		if v := lq.q[f.name]; v != "" {
			p[f.name] = v
			cond = append(cond, f.col+" = {"+f.name+":String}")
		}
	}
	var out api.LogQueryResult
	if g := lq.q["group"]; g != "" {
		if g != "client" && g != "user" {
			writeErr(w, http.StatusBadRequest, "group: client or user")
			return
		}
		sql := `SELECT ` + g + ` AS key, count() AS count, uniqExact(host) AS hosts, uniqExact(user) AS users, max(ts) AS last_ts
			FROM {db}.query_events WHERE ` + strings.Join(cond, " AND ") + ` GROUP BY key ORDER BY count DESC LIMIT ` + strconv.Itoa(api.LogQueryLimit) +
			` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
		merged := map[string]*api.LogQueryGroup{}
		err := s.chRows(r.Context(), lq.envs, sql, p, func(_ api.Env, line []byte) error {
			var row struct {
				Last chTime `json:"last_ts"`
				api.LogQueryGroup
			}
			if err := json.Unmarshal(line, &row); err != nil {
				return err
			}
			row.LogQueryGroup.Last = row.Last.Time
			if m, ok := merged[row.Key]; ok {
				m.Count += row.Count
				m.Hosts += row.Hosts
				m.Users = max(m.Users, row.Users)
				if row.Last.After(m.Last) {
					m.Last = row.Last.Time
				}
			} else {
				g := row.LogQueryGroup
				merged[row.Key] = &g
			}
			return nil
		})
		if err != nil {
			s.readerErr(w, err)
			return
		}
		for _, g := range merged {
			out.Groups = append(out.Groups, *g)
		}
		sort.Slice(out.Groups, func(i, j int) bool {
			if out.Groups[i].Count != out.Groups[j].Count {
				return out.Groups[i].Count > out.Groups[j].Count
			}
			return out.Groups[i].Key < out.Groups[j].Key
		})
		writeJSON(w, http.StatusOK, out)
		return
	}
	if v := lq.q["before"]; v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "before: RFC 3339")
			return
		}
		p["before"] = t.UTC().Format("2006-01-02 15:04:05.000000")
		cond = append(cond, "ts < {before:DateTime64(6)}")
	}
	sql := `SELECT ts, host, source, kind, user, client, conn_id, op, db, object, retcode, query FROM {db}.query_events WHERE ` +
		strings.Join(cond, " AND ") + ` ORDER BY ts DESC LIMIT ` + strconv.Itoa(api.LogQueryLimit+1) +
		` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
	shown := false
	err := s.chRows(r.Context(), lq.envs, sql, p, func(env api.Env, line []byte) error {
		var row struct {
			TS chTime `json:"ts"`
			api.LogQueryRow
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		row.LogQueryRow.TS = row.TS.Time
		if row.Query != "" {
			if hiddenFor(o, env) {
				row.Query, out.Hidden = "", true
			} else if env == api.EnvProd {
				shown = true
			}
		}
		out.Queries = append(out.Queries, row.LogQueryRow)
		return nil
	})
	if err != nil {
		s.readerErr(w, err)
		return
	}
	sort.SliceStable(out.Queries, func(i, j int) bool { return out.Queries[i].TS.After(out.Queries[j].TS) })
	if len(out.Queries) > api.LogQueryLimit {
		out.Queries, out.More = out.Queries[:api.LogQueryLimit], true
	}
	if shown {
		s.auditView(r, o, "queries", lq.host)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleLogChanges: GET /v1/logs/changes?env=&host=&since=&until=&kind=&category=&object=&before=&view=graph
// view=graph sums summary rows per minute and table, for the busiest tables (9).
func (s *Server) handleLogChanges(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	p := lq.params()
	cond := []string{"ts >= {since:DateTime64(6)}", "ts < {until:DateTime64(6)}", hostCond}
	if v := lq.q["object"]; v != "" {
		p["object"] = v
		cond = append(cond, "(object = {object:String} OR concat(db, '.', object) = {object:String})")
	}
	var out api.LogQueryResult
	if lq.q["view"] == "graph" {
		cond = append(cond, "kind = 'summary'")
		sql := `SELECT toStartOfMinute(ts) AS minute, any(host) AS any_host, db, object, sum(events) AS n_events, sum(rows) AS n_rows,
			sum(bytes) AS n_bytes FROM {db}.change_events WHERE ` + strings.Join(cond, " AND ") + ` GROUP BY minute, db, object ORDER BY minute LIMIT ` + strconv.Itoa(logGraphRows) +
			` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
		total := map[string]uint64{}
		var rows []api.LogChangeRow
		err := s.chRows(r.Context(), lq.envs, sql, p, func(_ api.Env, line []byte) error {
			var row struct {
				Minute chTime `json:"minute"`
				Host   string `json:"any_host"`
				Events uint64 `json:"n_events"`
				Rows   uint64 `json:"n_rows"`
				Bytes  uint64 `json:"n_bytes"`
				api.LogChangeRow
			}
			if err := json.Unmarshal(line, &row); err != nil {
				return err
			}
			c := &row.LogChangeRow
			c.TS, c.Host, c.Events, c.Rows, c.Bytes, c.Kind = row.Minute.Time, row.Host, row.Events, row.Rows, row.Bytes, logparse.ChangeSummary
			total[row.DB+"."+row.Object] += row.Rows
			rows = append(rows, row.LogChangeRow)
			return nil
		})
		if err != nil {
			s.readerErr(w, err)
			return
		}
		// keep the busiest tables; the rest add up under "(others)"
		names := make([]string, 0, len(total))
		for k := range total {
			names = append(names, k)
		}
		sort.Slice(names, func(i, j int) bool {
			if total[names[i]] != total[names[j]] {
				return total[names[i]] > total[names[j]]
			}
			return names[i] < names[j]
		})
		keep := map[string]bool{}
		for i, n := range names {
			if i < logGraphObjects {
				keep[n] = true
			}
		}
		others := map[time.Time]*api.LogChangeRow{}
		for _, row := range rows {
			if keep[row.DB+"."+row.Object] {
				out.Changes = append(out.Changes, row)
				continue
			}
			o, ok := others[row.TS]
			if !ok {
				o = &api.LogChangeRow{TS: row.TS, Host: row.Host, Object: "(others)", Kind: logparse.ChangeSummary}
				others[row.TS] = o
			}
			o.Events, o.Rows, o.Bytes = o.Events+row.Events, o.Rows+row.Rows, o.Bytes+row.Bytes
		}
		for _, o := range others {
			out.Changes = append(out.Changes, *o)
		}
		sort.SliceStable(out.Changes, func(i, j int) bool { return out.Changes[i].TS.Before(out.Changes[j].TS) })
		out.More = len(rows) >= logGraphRows
		writeJSON(w, http.StatusOK, out)
		return
	}
	if v := lq.q["kind"]; v != "" {
		p["kind"] = v
		cond = append(cond, "kind = {kind:String}")
	}
	if v := lq.q["category"]; v != "" {
		p["category"] = v
		cond = append(cond, "category = {category:String}")
	}
	if v := lq.q["before"]; v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "before: RFC 3339")
			return
		}
		p["before"] = t.UTC().Format("2006-01-02 15:04:05.000000")
		cond = append(cond, "ts < {before:DateTime64(6)}")
	}
	sql := `SELECT ts, host, source, kind, category, db, object, op, events, rows, bytes, pos, conn_id, session, statement
		FROM {db}.change_events WHERE ` + strings.Join(cond, " AND ") + ` ORDER BY ts DESC LIMIT ` + strconv.Itoa(api.LogQueryLimit+1) +
		` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`
	shown := false
	err := s.chRows(r.Context(), lq.envs, sql, p, func(env api.Env, line []byte) error {
		var row struct {
			TS chTime `json:"ts"`
			api.LogChangeRow
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		row.LogChangeRow.TS = row.TS.Time
		if row.Statement != "" {
			if hiddenFor(o, env) {
				row.Statement, out.Hidden = "", true
			} else if env == api.EnvProd {
				shown = true
			}
		}
		out.Changes = append(out.Changes, row.LogChangeRow)
		return nil
	})
	if err != nil {
		s.readerErr(w, err)
		return
	}
	sort.SliceStable(out.Changes, func(i, j int) bool { return out.Changes[i].TS.After(out.Changes[j].TS) })
	if len(out.Changes) > api.LogQueryLimit {
		out.Changes, out.More = out.Changes[:api.LogQueryLimit], true
	}
	if shown {
		s.auditView(r, o, "changes", lq.host)
	}
	writeJSON(w, http.StatusOK, out)
}
