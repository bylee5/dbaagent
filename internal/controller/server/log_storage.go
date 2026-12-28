package server

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// What the log collection page shows besides the rows (docs/log-collection.md 9 ①, ④): how many
// rows each server and source sent over the last day, and how big each table is. Both read
// ClickHouse as user reader and are kept for a minute.

const logCacheFor = time.Minute

// logVolumeSQL counts rows and body bytes by host, source and hour over the four tables.
const logVolumeSQL = `SELECT host, source, toUnixTimestamp(toStartOfHour(ts)) AS h, count() AS n, sum(b) AS nbytes FROM (
	SELECT ts, host, source, length(message) AS b FROM {db}.logs WHERE ts >= {since:DateTime64(6)}
	UNION ALL SELECT ts, host, source, length(query) FROM {db}.slow_queries WHERE ts >= {since:DateTime64(6)}
	UNION ALL SELECT ts, host, source, length(query) FROM {db}.query_events WHERE ts >= {since:DateTime64(6)}
	UNION ALL SELECT ts, host, source, length(statement) FROM {db}.change_events WHERE ts >= {since:DateTime64(6)}
) GROUP BY host, source, h SETTINGS output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow`

// handleLogVolume: GET /v1/logs/volume?env= — rows by hour of every server and source.
func (s *Server) handleLogVolume(w http.ResponseWriter, r *http.Request) {
	if !s.logOn() {
		writeErr(w, http.StatusNotFound, "log collection is off (log.clickhouse_url)")
		return
	}
	o := opFrom(r)
	envFilter := api.Env(r.URL.Query().Get("env"))
	all, err := s.logVolumeAll(r)
	if err != nil {
		s.readerErr(w, err)
		return
	}
	out := []api.LogVolume{}
	for _, v := range all {
		if o.can(v.Env, api.RoleViewer) && (envFilter == "" || v.Env == envFilter) {
			out = append(out, v)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) logVolumeAll(r *http.Request) ([]api.LogVolume, error) {
	rs := &s.reader
	rs.mu.Lock()
	if rs.vol != nil && s.now().Sub(rs.volAt) < logCacheFor {
		v := rs.vol
		rs.mu.Unlock()
		return v, nil
	}
	rs.mu.Unlock()
	now := s.now()
	first := now.Truncate(time.Hour).Add(-23 * time.Hour)
	y, m, d := now.In(kstZone).Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, kstZone)
	p := map[string]string{"since": first.UTC().Format("2006-01-02 15:04:05.000000")}
	byKey := map[string]*api.LogVolume{}
	err := s.chRows(r.Context(), allEnvs, logVolumeSQL, p, func(env api.Env, line []byte) error {
		var row struct {
			Host   string `json:"host"`
			Source string `json:"source"`
			H      int64  `json:"h"`
			N      uint64 `json:"n"`
			Bytes  uint64 `json:"nbytes"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		k := string(env) + "|" + row.Host + "|" + row.Source
		v := byKey[k]
		if v == nil {
			v = &api.LogVolume{Env: env, Host: row.Host, Source: row.Source, Hourly: make([]uint64, 24)}
			byKey[k] = v
		}
		hour := time.Unix(row.H, 0)
		if i := int(hour.Sub(first) / time.Hour); i >= 0 && i < 24 {
			v.Hourly[i] += row.N
			if i == 23 {
				v.LastHour += row.N
			}
		}
		if !hour.Before(today) {
			v.TodayRows += row.N
			v.TodayByte += row.Bytes
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]api.LogVolume, 0, len(byKey))
	for _, v := range byKey {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Env != out[j].Env {
			return envRank(out[i].Env) < envRank(out[j].Env)
		}
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Source < out[j].Source
	})
	rs.mu.Lock()
	rs.vol, rs.volAt = out, s.now()
	rs.mu.Unlock()
	return out, nil
}

// handleLogStorage: GET /v1/logs/storage — size, rows, oldest day and TTL of every table of the
// log databases (the diag tables included), from system.parts and system.tables.
func (s *Server) handleLogStorage(w http.ResponseWriter, r *http.Request) {
	if !s.logOn() {
		writeErr(w, http.StatusNotFound, "log collection is off (log.clickhouse_url)")
		return
	}
	o := opFrom(r)
	all, err := s.logStorageAll(r.Context())
	if err != nil {
		s.readerErr(w, err)
		return
	}
	out := []api.LogStorageTable{}
	for _, t := range all {
		if t.Env == "" || o.can(t.Env, api.RoleViewer) {
			out = append(out, t)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

var reTTL = regexp.MustCompile(`\bTTL (.*?)(?: SETTINGS |$)`)

func (s *Server) logStorageAll(ctx context.Context) ([]api.LogStorageTable, error) {
	rs := &s.reader
	rs.mu.Lock()
	if rs.sto != nil && s.now().Sub(rs.stoAt) < logCacheFor {
		v := rs.sto
		rs.mu.Unlock()
		return v, nil
	}
	rs.mu.Unlock()
	c, err := s.readerClient(ctx)
	if err != nil {
		return nil, err
	}
	prefix := s.cfg.Log.DatabasePrefix
	p := map[string]string{"re": "^" + regexp.QuoteMeta(prefix) + "_(prod|stg|dev|global)$"}
	tables := map[string]*api.LogStorageTable{}
	get := func(db, table string) *api.LogStorageTable {
		k := db + "." + table
		t := tables[k]
		if t == nil {
			t = &api.LogStorageTable{Database: db, Table: table}
			if e := api.Env(strings.TrimPrefix(db, prefix+"_")); e.Valid() {
				t.Env = e
			}
			tables[k] = t
		}
		return t
	}
	read := func(sql string, each func(line []byte) error) error {
		body, err := c.Query(ctx, sql+" SETTINGS output_format_json_quote_64bit_integers = 0 FORMAT JSONEachRow", p)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(body), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			if err := each([]byte(line)); err != nil {
				return err
			}
		}
		return nil
	}
	err = read(`SELECT database, name, engine_full FROM system.tables WHERE match(database, {re:String}) AND engine LIKE '%MergeTree'`, func(line []byte) error {
		var row struct{ Database, Name, Engine_full string }
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		t := get(row.Database, row.Name)
		if m := reTTL.FindStringSubmatch(row.Engine_full); m != nil {
			t.TTL = m[1]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = read(`SELECT database, table, partition, sum(rows) AS nrows, sum(bytes_on_disk) AS nbytes,
		sum(data_uncompressed_bytes) AS raw, count() AS nparts FROM system.parts
		WHERE active AND match(database, {re:String}) GROUP BY database, table, partition`, func(line []byte) error {
		var row struct {
			Database  string `json:"database"`
			Table     string `json:"table"`
			Partition string `json:"partition"`
			Rows      uint64 `json:"nrows"`
			Bytes     uint64 `json:"nbytes"`
			Raw       uint64 `json:"raw"`
			Parts     uint64 `json:"nparts"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		t := get(row.Database, row.Table)
		t.Rows += row.Rows
		t.Bytes += row.Bytes
		t.Uncompressed += row.Raw
		t.Parts += row.Parts
		day := strings.Trim(row.Partition, "'")
		if len(day) == 6 { // toYYYYMM
			day = day[:4] + "-" + day[4:]
		}
		t.Daily = append(t.Daily, api.LogDaily{Day: day, Rows: row.Rows, Bytes: row.Bytes})
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]api.LogStorageTable, 0, len(tables))
	for _, t := range tables {
		sort.Slice(t.Daily, func(i, j int) bool { return t.Daily[i].Day < t.Daily[j].Day })
		if len(t.Daily) > 0 {
			if d, err := time.ParseInLocation("2006-01-02", t.Daily[0].Day, time.UTC); err == nil {
				t.Oldest = &d
			} else if d, err := time.ParseInLocation("2006-01", t.Daily[0].Day, time.UTC); err == nil {
				t.Oldest = &d
			}
		}
		if len(t.Daily) > 30 {
			t.Daily = t.Daily[len(t.Daily)-30:]
		}
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Database != out[j].Database {
			return out[i].Database < out[j].Database
		}
		return out[i].Table < out[j].Table
	})
	rs.mu.Lock()
	rs.sto, rs.stoAt = out, s.now()
	rs.mu.Unlock()
	return out, nil
}
