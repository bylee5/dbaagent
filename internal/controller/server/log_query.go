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

const logQueryTimeout = 30 * time.Second

// ClickHouse accounts of reading and of the event export (6.5); tests use their own.
var chUserReader, chUserEvents = "reader", "events"

type readerState struct {
	mu       sync.Mutex
	client   *clickhouse.Client
	clientAt time.Time
	viewed   map[string]string // user|target → day (KST) of the last log.view audit
	vol      []api.LogVolume   // GET /v1/logs/volume of every env, a minute old at most
	volAt    time.Time
	sto      []api.LogStorageTable // GET /v1/logs/storage, a minute old at most
	stoAt    time.Time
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
// at most api.LogQueryMaxDays.
func (s *Server) readLogQuery(w http.ResponseWriter, r *http.Request) (logQuery, bool) {
	if !s.logOn() {
		writeErr(w, http.StatusNotFound, "log collection is off (log.clickhouse_url)")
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
	if !lq.since.Before(lq.until) || lq.until.Sub(lq.since) > api.LogQueryMaxDays*24*time.Hour {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("since must be before until, at most %d days apart", api.LogQueryMaxDays))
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

var reDigest = regexp.MustCompile(`^[0-9A-F]{32}$`)

// ParseDigest reads a digest as people paste it: the pt-query-digest ID with or without 0x, any
// case. It returns the 32 upper-case hex the tables hold.
func ParseDigest(v string) (string, bool) {
	v = strings.ToUpper(strings.TrimSpace(v))
	v = strings.TrimPrefix(v, "0X")
	return v, reDigest.MatchString(v)
}

// logSearch is one search of one table (9 ③): the rows of the period, newest first, with
// fixed SQL and every value a query parameter.
type logSearch struct {
	table  string            // ClickHouse table
	cols   string            // SELECT list
	body   string            // the statement column hidden from prod viewers, "" when none
	text   string            // the column q searches
	eq     map[string]string // URL parameter → column compared with =
	extra  []string          // more conditions
	params map[string]string
}

// run builds the conditions, reads every env and calls each with a row. It returns the SQL for
// the ClickHouse client and whether prod was left out of a body search.
func (s *Server) runLogSearch(w http.ResponseWriter, r *http.Request, lq logQuery, ls logSearch,
	each func(env api.Env, line []byte) error) (sqlText string, skipped bool, ok bool) {
	o := opFrom(r)
	p := lq.params()
	for k, v := range ls.params {
		p[k] = v
	}
	cond := []string{"ts >= {since:DateTime64(6)}", "ts < {until:DateTime64(6)}", hostCond}
	keys := make([]string, 0, len(ls.eq))
	for k := range ls.eq {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v := lq.q[k]; v != "" {
			p[k] = v
			cond = append(cond, ls.eq[k]+" = {"+k+":String}")
		}
	}
	cond = append(cond, ls.extra...)
	if v := lq.q["digest"]; v != "" {
		d, good := ParseDigest(v)
		if !good {
			writeErr(w, http.StatusBadRequest, "digest: the 32-hex query ID (0x… as pt-query-digest prints it)")
			return "", false, false
		}
		p["digest"] = d
		cond = append(cond, "digest = {digest:String}")
	}
	envs := lq.envs
	if v := lq.q["q"]; v != "" {
		p["q"] = v
		cond = append(cond, "positionCaseInsensitiveUTF8("+ls.text+", {q:String}) > 0")
		if ls.body != "" { // searching hidden bodies would tell what they hold
			envs = nil
			for _, e := range lq.envs {
				if hiddenFor(o, e) {
					skipped = true
					continue
				}
				envs = append(envs, e)
			}
		}
	}
	if v := lq.q["before"]; v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "before: RFC 3339")
			return "", false, false
		}
		p["before"] = t.UTC().Format("2006-01-02 15:04:05.000000")
		cond = append(cond, "ts < {before:DateTime64(6)}")
	}
	base := `SELECT ` + ls.cols + ` FROM {db}.` + ls.table + ` WHERE ` + strings.Join(cond, " AND ") +
		` ORDER BY ts DESC LIMIT ` + strconv.Itoa(api.LogQueryLimit+1)
	if err := s.chRows(r.Context(), envs, base+` SETTINGS final = 1, output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`, p, each); err != nil {
		s.readerErr(w, err)
		return "", false, false
	}
	return s.clientSQL(base+` SETTINGS final = 1`, p, envs), skipped, true
}

var reSQLParam = regexp.MustCompile(`\{(\w+):([A-Za-z0-9()]+)\}`)

// clientSQL writes a search for the ClickHouse client: values in place of the parameters, the
// env database (dba_logs_all when several envs were read).
func (s *Server) clientSQL(sql string, p map[string]string, envs []api.Env) string {
	db := s.cfg.Log.DatabasePrefix + "_all"
	if len(envs) == 1 {
		db = s.logDatabase(envs[0])
	}
	sql = strings.ReplaceAll(sql, "{db}", db)
	return reSQLParam.ReplaceAllStringFunc(sql, func(m string) string {
		g := reSQLParam.FindStringSubmatch(m)
		v := p[g[1]]
		if strings.HasPrefix(g[2], "Array") {
			return v
		}
		return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
	})
}

// hide blanks a prod body and its fingerprint for a viewer, and says whether prod bodies were
// shown (for the log.view audit).
func hide(o operator, env api.Env, body *string, n *api.LogNorm, hidden, shown *bool) {
	if *body == "" && n.Fingerprint == "" {
		return
	}
	if hiddenFor(o, env) {
		*body, n.Fingerprint, *hidden = "", "", true
	} else if env == api.EnvProd {
		*shown = true
	}
}

func finish[T any](rows []T, ts func(T) time.Time) ([]T, bool) {
	sort.SliceStable(rows, func(i, j int) bool { return ts(rows[i]).After(ts(rows[j])) })
	if len(rows) > api.LogQueryLimit {
		return rows[:api.LogQueryLimit], true
	}
	return rows, false
}

// handleLogSearch: GET /v1/logs/search?env=&host=&source=&since=&until=&q=&level=&digest=&before=
// — the logs table (messages are not statement bodies: every viewer sees them).
func (s *Server) handleLogSearch(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	ls := logSearch{table: "logs", text: "message", eq: map[string]string{"source": "source"},
		cols: "ts, env, host, source, level, component, code, message, fingerprint, digest, norm_ver, attrs"}
	if v := lq.q["level"]; v != "" {
		lv := levelsFrom(v)
		if lv == nil {
			writeErr(w, http.StatusBadRequest, "level: fatal, error, warning, info or debug")
			return
		}
		ls.params = map[string]string{"levels": "['" + strings.Join(lv, "','") + "']"}
		ls.extra = append(ls.extra, "has({levels:Array(String)}, level)")
	}
	var out api.LogQueryResult
	sqlText, _, ok := s.runLogSearch(w, r, lq, ls, func(_ api.Env, line []byte) error {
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
	if !ok {
		return
	}
	out.Logs, out.More = finish(out.Logs, func(x api.LogSearchRow) time.Time { return x.TS })
	out.SQL = sqlText
	writeJSON(w, http.StatusOK, out)
}

// handleLogSlow: GET /v1/logs/slow?env=&host=&source=&user=&db=&since=&until=&q=&digest=&before=
// — slow queries, one row each. Counting them by digest is the analysis system's (LA43, 16).
func (s *Server) handleLogSlow(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	ls := logSearch{table: "slow_queries", body: "query", text: "query",
		eq:   map[string]string{"source": "source", "user": "user", "db": "db"},
		cols: "ts, env, host, source, user, client, db, ns, op, duration_ms, lock_ms, rows_sent, rows_examined, query, fingerprint, digest, norm_ver"}
	var out api.LogQueryResult
	shown := false
	sqlText, skipped, ok := s.runLogSearch(w, r, lq, ls, func(env api.Env, line []byte) error {
		var row struct {
			TS chTime `json:"ts"`
			api.LogSlowRow
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		x := row.LogSlowRow
		x.TS = row.TS.Time
		hide(o, env, &x.Query, &x.LogNorm, &out.Hidden, &shown)
		out.Slow = append(out.Slow, x)
		return nil
	})
	if !ok {
		return
	}
	out.Slow, out.More = finish(out.Slow, func(x api.LogSlowRow) time.Time { return x.TS })
	out.Hidden, out.SQL = out.Hidden || skipped, sqlText
	if shown {
		s.auditView(r, o, "slow", lq.host)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleLogQueries: GET /v1/logs/queries?env=&host=&kind=general|audit&user=&op=&db=&client=&object=&since=&until=&q=&digest=&before=
func (s *Server) handleLogQueries(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	ls := logSearch{table: "query_events", body: "query", text: "query",
		eq:   map[string]string{"source": "source", "kind": "kind", "user": "user", "op": "op", "db": "db", "client": "client", "object": "object"},
		cols: "ts, env, host, source, kind, user, client, conn_id, op, db, object, retcode, query, fingerprint, digest, norm_ver"}
	var out api.LogQueryResult
	shown := false
	sqlText, skipped, ok := s.runLogSearch(w, r, lq, ls, func(env api.Env, line []byte) error {
		var row struct {
			TS chTime `json:"ts"`
			api.LogQueryRow
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		x := row.LogQueryRow
		x.TS = row.TS.Time
		hide(o, env, &x.Query, &x.LogNorm, &out.Hidden, &shown)
		out.Queries = append(out.Queries, x)
		return nil
	})
	if !ok {
		return
	}
	out.Queries, out.More = finish(out.Queries, func(x api.LogQueryRow) time.Time { return x.TS })
	out.Hidden, out.SQL = out.Hidden || skipped, sqlText
	if shown {
		s.auditView(r, o, "queries", lq.host)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleLogChanges: GET /v1/logs/changes?env=&host=&since=&until=&kind=&category=&object=&q=&digest=&before=
func (s *Server) handleLogChanges(w http.ResponseWriter, r *http.Request) {
	lq, ok := s.readLogQuery(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	ls := logSearch{table: "change_events", body: "statement", text: "statement",
		eq:   map[string]string{"source": "source", "kind": "kind", "category": "category"},
		cols: "ts, env, host, source, kind, category, db, object, op, events, rows, bytes, pos, conn_id, session, statement, fingerprint, digest, norm_ver"}
	if v := lq.q["object"]; v != "" {
		ls.params = map[string]string{"object": v}
		ls.extra = append(ls.extra, "(object = {object:String} OR concat(db, '.', object) = {object:String})")
	}
	var out api.LogQueryResult
	shown := false
	sqlText, skipped, ok := s.runLogSearch(w, r, lq, ls, func(env api.Env, line []byte) error {
		var row struct {
			TS chTime `json:"ts"`
			api.LogChangeRow
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		x := row.LogChangeRow
		x.TS = row.TS.Time
		hide(o, env, &x.Statement, &x.LogNorm, &out.Hidden, &shown)
		out.Changes = append(out.Changes, x)
		return nil
	})
	if !ok {
		return
	}
	out.Changes, out.More = finish(out.Changes, func(x api.LogChangeRow) time.Time { return x.TS })
	out.Hidden, out.SQL = out.Hidden || skipped, sqlText
	if shown {
		s.auditView(r, o, "changes", lq.host)
	}
	writeJSON(w, http.StatusOK, out)
}
