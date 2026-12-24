package logparse

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"
)

// MySQL binlog summary (docs/log-collection.md 3.2, 6.2, 11.1, LA12, LA39). Row values are never
// kept: rows events only add to per-minute counts of (db, table, op). DDL, big transactions and
// security events become rows of their own. Statements lose their passwords (Redact).

// Change kinds and security categories (6.2, 11.1).
const (
	ChangeSummary  = "summary"
	ChangeDDL      = "ddl"
	ChangeBigTxn   = "big_txn"
	ChangeSecurity = "security"

	CatDCL         = "dcl"
	CatSystemTable = "system_table"
	CatDestroy     = "destroy"
	CatRoutine     = "routine"
	CatUserAdmin   = "user_admin"
)

// Big transaction limits (6.2).
const (
	BigTxnRows  = 10000
	BigTxnBytes = 64 << 20
)

// BinlogPos is a place in a binlog: a file name and a byte offset.
type BinlogPos struct {
	File string `json:"file"`
	Off  int64  `json:"off"`
}

func (p BinlogPos) String() string { return fmt.Sprintf("%s:%d", p.File, p.Off) }

// BinlogSummary turns the events of one server's binlog, in order, into change_events rows.
type BinlogSummary struct {
	Env, Host, Source string
	Managed           bool
	// Key goes into the row_id of summary rows: "" for a server's own binlog (minutes do not
	// split), the object key for uploaded files (a minute may span two objects).
	Key string
	// Close is how long after its end a minute stays open for late transactions; 1 minute.
	Close time.Duration

	// LastClosed is the newest minute already sent. It is saved with the position: after a
	// restart, transactions of that minute or older go to the next minute, so a summary row is
	// never sent again with fewer rows (the same row_id replaces the old one).
	LastClosed time.Time

	minutes []*binlogMinute // open minutes, oldest first
	tx      *binlogTx
	tables  map[uint64]string // table id → db.table (from table map events)
	gtid    string
}

type binlogMinute struct {
	at    time.Time
	start BinlogPos // the first transaction of the minute
	pos   string
	sums  map[[3]string]*ChangeRow
}

type binlogTx struct {
	start  BinlogPos
	at     time.Time // commit time
	minute *binlogMinute
	gtid   string
	conn   uint64
	rows   uint64
	bytes  uint64
	perTbl map[[3]string]uint64 // db, table, op → rows
	sys    map[[3]string]uint64 // mysql.* writes
	firstT time.Time
}

func (s *BinlogSummary) meta(ts time.Time, id uint64) Meta {
	return Meta{TS: Time{ts.UTC()}, Env: s.Env, Host: s.Host, Managed: s.Managed, Engine: "mysql", Source: s.Source, RowID: id}
}

// Add takes one event read at pos (where the event starts) and returns the rows it completes.
func (s *BinlogSummary) Add(ev *replication.BinlogEvent, pos BinlogPos) []Row {
	if s.tables == nil {
		s.tables = map[uint64]string{}
	}
	if s.Close == 0 {
		s.Close = time.Minute
	}
	h := ev.Header
	evTime := time.Unix(int64(h.Timestamp), 0).UTC()
	switch e := ev.Event.(type) {
	case *replication.TransactionPayloadEvent:
		var out []Row
		for _, in := range e.Events {
			out = append(out, s.Add(in, pos)...)
		}
		return out
	case *replication.GTIDEvent:
		at := evTime
		if e.ImmediateCommitTimestamp > 0 {
			at = time.UnixMicro(int64(e.ImmediateCommitTimestamp)).UTC()
		}
		s.gtid = ""
		if len(e.SID) == 16 && e.GNO > 0 {
			s.gtid = fmt.Sprintf("%x-%x-%x-%x-%x:%d", e.SID[0:4], e.SID[4:6], e.SID[6:8], e.SID[8:10], e.SID[10:16], e.GNO)
		}
		s.begin(pos, at, s.gtid)
	case *replication.QueryEvent:
		q := strings.TrimSpace(string(e.Query))
		up := strings.ToUpper(firstWords(q, 2))
		switch {
		case up == "BEGIN" || strings.HasPrefix(up, "XA START") || strings.HasPrefix(up, "XA BEGIN"):
			if s.tx == nil {
				s.begin(pos, evTime, s.gtid)
			}
			s.tx.conn = uint64(e.SlaveProxyID)
			return nil
		case up == "COMMIT" || up == "ROLLBACK" || strings.HasPrefix(up, "XA "):
			return s.commit()
		case strings.HasPrefix(up, "SAVEPOINT") || strings.HasPrefix(up, "ROLLBACK TO"):
			return nil
		}
		if s.tx == nil {
			s.begin(pos, evTime, s.gtid)
		}
		s.tx.conn = uint64(e.SlaveProxyID)
		row := s.statement(q, string(e.Schema), evTime, pos, uint64(e.SlaveProxyID))
		out := []Row{row}
		// a DDL is its own transaction (implicit commit)
		return append(out, s.commit()...)
	case *replication.TableMapEvent:
		s.tables[e.TableID] = string(e.Schema) + "." + string(e.Table)
	case *replication.RowsEvent:
		if s.tx == nil {
			s.begin(pos, evTime, s.gtid)
		}
		op := rowsOp(h.EventType)
		if op == "" || e.Table == nil {
			return nil
		}
		n := uint64(len(e.Rows))
		if op == "update" {
			n /= 2 // before and after images
		}
		db, tbl := string(e.Table.Schema), string(e.Table.Table)
		s.count(db, tbl, op, n, uint64(h.EventSize))
	case *replication.XIDEvent:
		return s.commit()
	}
	return nil
}

func rowsOp(t replication.EventType) string {
	switch t {
	case replication.WRITE_ROWS_EVENTv0, replication.WRITE_ROWS_EVENTv1, replication.WRITE_ROWS_EVENTv2:
		return "insert"
	case replication.UPDATE_ROWS_EVENTv0, replication.UPDATE_ROWS_EVENTv1, replication.UPDATE_ROWS_EVENTv2,
		replication.PARTIAL_UPDATE_ROWS_EVENT:
		return "update"
	case replication.DELETE_ROWS_EVENTv0, replication.DELETE_ROWS_EVENTv1, replication.DELETE_ROWS_EVENTv2:
		return "delete"
	}
	return ""
}

// begin opens a transaction committed at at; its counts go to at's minute, or to a later open
// one when that minute is already sent.
func (s *BinlogSummary) begin(pos BinlogPos, at time.Time, gtid string) {
	m := at.Truncate(time.Minute)
	if !s.LastClosed.IsZero() && !m.After(s.LastClosed) {
		m = s.LastClosed.Add(time.Minute)
	}
	if n := len(s.minutes); n > 0 && m.Before(s.minutes[n-1].at) {
		m = s.minutes[n-1].at // keep minutes in binlog order
	}
	var min *binlogMinute
	if n := len(s.minutes); n > 0 && s.minutes[n-1].at.Equal(m) {
		min = s.minutes[n-1]
	} else {
		p := pos.String()
		if gtid != "" {
			p = gtid
		}
		min = &binlogMinute{at: m, start: pos, pos: p, sums: map[[3]string]*ChangeRow{}}
		s.minutes = append(s.minutes, min)
	}
	s.tx = &binlogTx{start: pos, at: at, minute: min, gtid: gtid, perTbl: map[[3]string]uint64{}, sys: map[[3]string]uint64{}}
}

func (s *BinlogSummary) count(db, tbl, op string, rows, bytes uint64) {
	t := s.tx
	k := [3]string{db, tbl, op}
	sum := t.minute.sums[k]
	if sum == nil {
		sum = &ChangeRow{Kind: ChangeSummary, DB: db, Object: tbl, Op: op, Pos: t.minute.pos}
		sum.Meta = s.meta(t.minute.at, RowID(s.Host, s.Source, s.Key, t.minute.at.Format(time.RFC3339), db, tbl, op))
		t.minute.sums[k] = sum
	}
	sum.Events++
	sum.Rows += rows
	sum.Bytes += bytes
	t.rows += rows
	t.bytes += bytes
	t.perTbl[k] += rows
	if strings.EqualFold(db, "mysql") {
		t.sys[k] += rows
	}
}

// commit ends the transaction: mysql.* writes become security rows, a big one a big_txn row.
func (s *BinlogSummary) commit() []Row {
	t := s.tx
	s.tx = nil
	if t == nil {
		return nil
	}
	var out []Row
	keys := make([][3]string, 0, len(t.sys))
	for k := range t.sys {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
	for _, k := range keys {
		r := &ChangeRow{Kind: ChangeSecurity, Category: CatSystemTable, DB: k[0], Object: k[1], Op: k[2], Events: 1, Rows: t.sys[k],
			Pos: txPos(t), ConnID: t.conn, Statement: fmt.Sprintf("%s %d row(s) of %s.%s", k[2], t.sys[k], k[0], k[1])}
		r.Meta = s.meta(t.at, RowID(s.Host, s.Source, t.start.String(), "sys", k[0], k[1], k[2]))
		out = append(out, r)
	}
	if t.rows >= BigTxnRows || t.bytes >= BigTxnBytes {
		var top [3]string
		var parts []string
		tk := make([][3]string, 0, len(t.perTbl))
		for k := range t.perTbl {
			tk = append(tk, k)
		}
		sort.Slice(tk, func(i, j int) bool { return t.perTbl[tk[i]] > t.perTbl[tk[j]] })
		for i, k := range tk {
			if i == 0 {
				top = k
			}
			parts = append(parts, fmt.Sprintf("%s %s.%s %d", k[2], k[0], k[1], t.perTbl[k]))
		}
		stmt, cut := Clip(strings.Join(parts, ", "), 4096)
		r := &ChangeRow{Kind: ChangeBigTxn, DB: top[0], Object: top[1], Op: top[2], Events: 1, Rows: t.rows, Bytes: t.bytes,
			Pos: txPos(t), ConnID: t.conn, Statement: stmt, Truncated: cut}
		r.Meta = s.meta(t.at, RowID(s.Host, s.Source, t.start.String(), "big"))
		out = append(out, r)
	}
	return out
}

func txPos(t *binlogTx) string {
	if t.gtid != "" {
		return t.gtid
	}
	return t.start.String()
}

// statement makes the row of a DDL, DCL or other statement event.
func (s *BinlogSummary) statement(q, schema string, at time.Time, pos BinlogPos, conn uint64) Row {
	kind, cat := ChangeDDL, StatementCategory(q)
	if cat != "" {
		kind = ChangeSecurity
	}
	stmt, cut := Clip(Redact(q), MaxStatement)
	db, obj := schema, ""
	if d, o := statementObject(q); o != "" {
		obj = o
		if d != "" {
			db = d
		}
	}
	p := pos.String()
	if s.tx != nil && s.tx.gtid != "" {
		p = s.tx.gtid
	}
	r := &ChangeRow{Kind: kind, Category: cat, DB: db, Object: obj, Op: "ddl", Events: 1, Pos: p, ConnID: conn, Statement: stmt, Truncated: cut}
	r.Meta = s.meta(at, RowID(s.Host, s.Source, pos.String()))
	return r
}

var (
	reDCL         = regexp.MustCompile(`(?is)^(?:(?:CREATE|ALTER|DROP|RENAME)\s+USER\b|GRANT\b|REVOKE\b|SET\s+PASSWORD\b|(?:CREATE|DROP)\s+ROLE\b|SET\s+DEFAULT\s+ROLE\b)`)
	reDestroy     = regexp.MustCompile(`(?is)^(?:DROP\s+(?:DATABASE|SCHEMA|TABLE|TEMPORARY\s+TABLE)\b|TRUNCATE\b|RENAME\s+TABLE\b)`)
	reRoutine     = regexp.MustCompile(`(?is)^(?:CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(?:DEFINER\s*=\s*\S+\s+)?(?:SQL\s+SECURITY\s+\w+\s+)?(?:AGGREGATE\s+)?(?:TRIGGER|PROCEDURE|FUNCTION|EVENT)\b`)
	reLeadComment = regexp.MustCompile(`(?s)^(?:\s*/\*.*?\*/|\s*#[^\n]*\n|\s*--[^\n]*\n)*\s*`)
	reObject      = regexp.MustCompile("(?is)\\b(?:TABLE|DATABASE|SCHEMA|VIEW|TRIGGER|PROCEDURE|FUNCTION|EVENT|INDEX\\s+\\S+\\s+ON)\\s+(?:IF\\s+(?:NOT\\s+)?EXISTS\\s+)?(`[^`]+`|[\\w$]+)(?:\\.(`[^`]+`|[\\w$]+))?")
)

// StatementCategory is the security category of a statement (11.1); "" for other statements.
func StatementCategory(q string) string {
	q = reLeadComment.ReplaceAllString(q, "")
	switch {
	case reDCL.MatchString(q):
		return CatDCL
	case reDestroy.MatchString(q):
		return CatDestroy
	case reRoutine.MatchString(q):
		return CatRoutine
	}
	return ""
}

// statementObject finds the db and object a DDL names (best effort).
func statementObject(q string) (db, obj string) {
	q = reLeadComment.ReplaceAllString(q, "")
	if strings.HasPrefix(strings.ToUpper(q), "CREATE DATABASE") || strings.HasPrefix(strings.ToUpper(q), "DROP DATABASE") ||
		strings.HasPrefix(strings.ToUpper(q), "CREATE SCHEMA") || strings.HasPrefix(strings.ToUpper(q), "DROP SCHEMA") {
		m := reObject.FindStringSubmatch(q)
		if m != nil {
			return unquote(m[1]), ""
		}
		return "", ""
	}
	m := reObject.FindStringSubmatch(q)
	if m == nil {
		return "", ""
	}
	if m[2] != "" {
		return unquote(m[1]), unquote(m[2])
	}
	return "", unquote(m[1])
}

func unquote(s string) string { return strings.Trim(s, "`") }

func firstWords(s string, n int) string {
	s = reLeadComment.ReplaceAllString(s, "")
	f := strings.Fields(s)
	if len(f) > n {
		f = f[:n]
	}
	return strings.Join(f, " ")
}

// CloseMinutes returns the summary rows of the minutes that are over: older than the newest
// transaction's minute, or ended more than Close before now.
func (s *BinlogSummary) CloseMinutes(now time.Time, all bool) []Row {
	var out []Row
	for len(s.minutes) > 0 {
		m := s.minutes[0]
		newer := len(s.minutes) > 1
		inTx := s.tx != nil && s.tx.minute == m
		if !all && (inTx || (!newer && now.Before(m.at.Add(time.Minute+s.Close)))) {
			break
		}
		if inTx && all {
			break // a transaction still being read keeps its minute open
		}
		keys := make([][3]string, 0, len(m.sums))
		for k := range m.sums {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
		for _, k := range keys {
			out = append(out, m.sums[k])
		}
		s.LastClosed = m.at
		s.minutes = s.minutes[1:]
	}
	return out
}

// Resume is where reading starts again after a restart so that nothing is lost or counted
// twice in a summary row: the first transaction of the oldest open minute, else the start of
// a transaction being read, else end.
func (s *BinlogSummary) Resume(end BinlogPos) BinlogPos {
	if len(s.minutes) > 0 {
		return s.minutes[0].start
	}
	if s.tx != nil {
		return s.tx.start
	}
	return end
}

// Pending says whether a transaction or a minute is open.
func (s *BinlogSummary) Pending() bool { return len(s.minutes) > 0 || s.tx != nil }
