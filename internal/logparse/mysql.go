package logparse

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MySQL error log (3.2): "2026-12-23T07:58:39.123456+09:00 0 [Note] [MY-010116] [Server] …".
var reMySQLError = regexp.MustCompile(`(?s)^(\S+) (\d+) \[(\w+)\] (?:\[(MY-\d+)\] )?(?:\[(\w+)\] )?(.*)$`)

// reAccessDenied finds the MY-010926 note (log_error_verbosity = 3): a login that failed.
var reAccessDenied = regexp.MustCompile(`Access denied for user '([^']*)'@'([^']*)'`)

type mysqlError struct{ src Source }

func (p *mysqlError) Parse(rec Record) ([]Row, bool) {
	m := reMySQLError.FindStringSubmatch(rec.Text)
	if m == nil {
		return p.src.raw(rec), false
	}
	ts, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return p.src.raw(rec), false
	}
	msg, cut := Clip(m[6], MaxLine)
	rows := []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: level(m[3]), Component: m[5], Code: m[4],
		Message: msg, Attrs: map[string]string{"thread": m[2]}, Truncated: cut || rec.Truncated}}
	if m[4] == "MY-010926" {
		if a := reAccessDenied.FindStringSubmatch(m[6]); a != nil {
			conn, _ := strconv.ParseUint(m[2], 10, 64)
			rows = append(rows, &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit,
				User: a[1], Client: a[2], ConnID: conn, Op: OpFailedConnect, Retcode: 1045})
		}
	}
	return rows, true
}

// MySQL slow log (3.2).
var (
	reSlowUser  = regexp.MustCompile(`^# User@Host: (\S*)\[([^\]]*)\] @ ?(\S*) \[([^\]]*)\](?:\s+Id:\s*(\d+))?`)
	reSlowSetTS = regexp.MustCompile(`^SET timestamp=(\d+);$`)
	reSlowUse   = regexp.MustCompile("^use `?([^`;]+)`?;$")
)

type mysqlSlow struct {
	src Source
	db  map[uint64]string // last "use" per connection: mysqld writes it only when it changes
}

func (p *mysqlSlow) Parse(rec Record) ([]Row, bool) {
	if isMySQLHeader(rec.Text) || strings.HasPrefix(rec.Text, "Tcp port:") {
		return nil, true
	}
	lines := strings.Split(rec.Text, "\n")
	var (
		ts     time.Time
		setTS  time.Time
		r      = &SlowRow{}
		conn   uint64
		body   []string
		header bool
	)
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "# Time: "):
			t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(l[len("# Time: "):]))
			if err == nil {
				ts = t
			}
			header = true
		case strings.HasPrefix(l, "# User@Host:"):
			if m := reSlowUser.FindStringSubmatch(l); m != nil {
				r.User = m[2]
				if r.User == "" {
					r.User = m[1]
				}
				r.Client = m[4]
				if r.Client == "" {
					r.Client = m[3]
				}
				conn, _ = strconv.ParseUint(m[5], 10, 64)
			}
			header = true
		case strings.HasPrefix(l, "# Query_time:"):
			slowStats(l[2:], r)
			header = true
		case strings.HasPrefix(l, "# ") && len(body) == 0:
			// other header lines (log_slow_extra continuation, administrator command)
			if strings.HasPrefix(l, "# administrator command: ") {
				body = append(body, l[2:])
			}
		default:
			if m := reSlowSetTS.FindStringSubmatch(l); m != nil && len(body) == 0 {
				if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					setTS = time.Unix(n, 0)
				}
				continue
			}
			if m := reSlowUse.FindStringSubmatch(l); m != nil && len(body) == 0 {
				r.DB = m[1]
				continue
			}
			body = append(body, l)
		}
	}
	if !header {
		return p.src.raw(rec), false
	}
	if p.db == nil {
		p.db = map[uint64]string{}
	}
	if r.DB != "" {
		if len(p.db) > 50000 {
			clear(p.db)
		}
		p.db[conn] = r.DB
	} else {
		r.DB = p.db[conn]
	}
	switch {
	case !ts.IsZero():
	case !setTS.IsZero():
		ts = setTS
	default:
		ts = rec.Time
	}
	r.Meta = p.src.meta(ts, rec.Key, TableSlow)
	q := strings.TrimSpace(strings.Join(body, "\n"))
	r.Query, r.Truncated = Clip(q, MaxStatement)
	r.Truncated = r.Truncated || rec.Truncated
	r.Op = firstWord(q)
	r.Fingerprint, r.FPText = Fingerprint(q)
	return []Row{r}, true
}

// slowStats reads "Query_time: 1.2  Lock_time: 0.0 Rows_sent: 1  Rows_examined: 9 …".
func slowStats(s string, r *SlowRow) {
	f := strings.Fields(s)
	for i := 0; i+1 < len(f); i += 2 {
		k, v := strings.TrimSuffix(f[i], ":"), f[i+1]
		switch k {
		case "Query_time":
			x, _ := strconv.ParseFloat(v, 64)
			r.DurationMS = x * 1000
		case "Lock_time":
			x, _ := strconv.ParseFloat(v, 64)
			r.LockMS = x * 1000
		case "Rows_sent":
			r.RowsSent, _ = strconv.ParseUint(v, 10, 64)
		case "Rows_examined":
			r.RowsExamined, _ = strconv.ParseUint(v, 10, 64)
		}
	}
}

// firstWord is the lower-case first keyword of a statement: its op.
func firstWord(q string) string {
	q = strings.TrimLeft(q, " \t\n(")
	for strings.HasPrefix(q, "/*") {
		i := strings.Index(q, "*/")
		if i < 0 {
			return ""
		}
		q = strings.TrimLeft(q[i+2:], " \t\n(")
	}
	end := strings.IndexFunc(q, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_')
	})
	if end < 0 {
		end = len(q)
	}
	return strings.ToLower(q[:end])
}

// MySQL general log (3.2): "<ts>\t   15 Connect\tuser@host on db using Socket".
var (
	reGeneral        = regexp.MustCompile(`(?s)^(\S+)\s+(\d+) ([^\t]*)\t?(.*)$`)
	reGeneralConnect = regexp.MustCompile(`^(\S*)@(\S*) on (\S*)`)
	reGeneralDenied  = regexp.MustCompile(`^'([^']*)'@'([^']*)'`)
)

type genConn struct{ user, client, db string }

type mysqlGeneral struct {
	src   Source
	conns map[uint64]*genConn
}

func (p *mysqlGeneral) Parse(rec Record) ([]Row, bool) {
	if isMySQLHeader(strings.SplitN(rec.Text, "\n", 2)[0]) {
		return nil, true
	}
	m := reGeneral.FindStringSubmatch(rec.Text)
	if m == nil {
		return p.src.raw(rec), false
	}
	ts, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return p.src.raw(rec), false
	}
	id, _ := strconv.ParseUint(m[2], 10, 64)
	cmd, arg := strings.TrimSpace(m[3]), m[4]
	c := p.conns[id]
	r := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindGeneral, ConnID: id, Op: cmd}
	switch cmd {
	case "Connect":
		if d := reGeneralDenied.FindStringSubmatch(arg); d != nil {
			r.User, r.Client, r.Retcode = d[1], d[2], 1045
			delete(p.conns, id)
			break
		}
		if len(p.conns) > 50000 {
			clear(p.conns)
		}
		c = &genConn{}
		if cm := reGeneralConnect.FindStringSubmatch(arg); cm != nil {
			c.user, c.client, c.db = cm[1], cm[2], cm[3]
		}
		p.conns[id] = c
	case "Init DB":
		if c != nil {
			c.db = strings.TrimSpace(arg)
		}
	case "Quit":
		delete(p.conns, id)
	case "Query", "Execute", "Prepare":
		r.Fingerprint, _ = Fingerprint(arg)
	}
	if c != nil && r.User == "" {
		r.User, r.Client, r.DB = c.user, c.client, c.db
	}
	r.Query, r.Truncated = Clip(arg, MaxStatement)
	r.Truncated = r.Truncated || rec.Truncated
	return []Row{r}, true
}

// mysqlAudit reads the server_audit (MariaDB audit plugin) CSV line, which RDS MySQL writes too,
// and Aurora's advanced auditing line, whose first field is Unix microseconds (3.2, 3.4):
// time,serverhost,username,host,connectionid,queryid,operation,database,object,retcode[,…]
type mysqlAudit struct{ src Source }

func (p *mysqlAudit) Parse(rec Record) ([]Row, bool) {
	f := strings.SplitN(rec.Text, ",", 9)
	if len(f) < 9 {
		return p.src.raw(rec), false
	}
	ts, ok := p.time(f[0])
	if !ok {
		return p.src.raw(rec), false
	}
	object, rest, ok := auditObject(f[8])
	if !ok {
		return p.src.raw(rec), false
	}
	retcode, _ := strconv.ParseInt(strings.SplitN(rest, ",", 2)[0], 10, 32)
	conn, _ := strconv.ParseUint(f[4], 10, 64)
	qid, _ := strconv.ParseUint(f[5], 10, 64)
	r := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit, User: f[2], Client: f[3],
		ConnID: conn, QueryID: qid, Op: f[6], DB: f[7], Retcode: int32(retcode)}
	if r.Op == "CONNECT" && retcode != 0 {
		r.Op = OpFailedConnect
	}
	if strings.HasPrefix(r.Op, "QUERY") {
		r.Query, r.Truncated = Clip(object, MaxStatement)
		r.Fingerprint, _ = Fingerprint(object)
	} else {
		r.Object = object
	}
	r.Truncated = r.Truncated || rec.Truncated
	return []Row{r}, true
}

func (p *mysqlAudit) time(s string) (time.Time, bool) {
	if len(s) == 16 && isDigits(s) { // Aurora: Unix microseconds
		n, _ := strconv.ParseInt(s, 10, 64)
		return time.UnixMicro(n), true
	}
	t, err := time.ParseInLocation("20060102 15:04:05", s, p.src.Loc)
	return t, err == nil
}

// auditObject splits "object,retcode…": a quoted object may hold commas and backslash escapes.
func auditObject(s string) (object, rest string, ok bool) {
	if !strings.HasPrefix(s, "'") {
		i := strings.IndexByte(s, ',')
		if i < 0 {
			return "", "", false
		}
		return s[:i], s[i+1:], true
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			if i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(s[i])
				}
			}
		case '\'':
			if i+1 < len(s) && s[i+1] == ',' {
				return b.String(), s[i+2:], true
			}
			if i+1 == len(s) {
				return b.String(), "", true
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return "", "", false
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}
