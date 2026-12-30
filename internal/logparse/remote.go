package logparse

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Formats of remote sources (docs/log-collection.md 3.4-3.6).
const (
	FormatPostgreSQL  = "postgresql"
	FormatMSSQLError  = "mssql_error"
	FormatMSSQLAgent  = "mssql_agent"
	FormatMSSQLAudit  = "mssql_audit"
	FormatSyslog      = "syslog"
	FormatWindowsXML  = "windows_event_xml"
	FormatText        = "text"
	FormatDMSTask     = "dms_task"     // AWS DMS task log (CloudWatch dms-task-<id> streams)
	FormatMySQLBinlog = "mysql_binlog" // binary: read by L3, not by a Parser
)

// RemoteFormats are the formats a remote source may name.
var RemoteFormats = []string{FormatMySQLError, FormatMySQLSlow, FormatMySQLGeneral, FormatMySQLAudit, FormatMongod,
	FormatPostgreSQL, FormatMSSQLError, FormatMSSQLAgent, FormatMSSQLAudit, FormatSyslog, FormatWindowsXML, FormatText,
	FormatDMSTask}

// DecodeText turns file bytes into UTF-8 (3.5): a BOM decides, else enc ("utf-16le", "utf-16be",
// "" or "utf-8").
func DecodeText(b []byte, enc string) string {
	switch {
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		return string(b[3:])
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
		return utf16Text(b[2:], false)
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		return utf16Text(b[2:], true)
	}
	switch strings.ToLower(enc) {
	case "utf-16le", "utf16le", "utf-16":
		return utf16Text(b, false)
	case "utf-16be", "utf16be":
		return utf16Text(b, true)
	}
	if !utf8.Valid(b) {
		return strings.ToValidUTF8(string(b), "\uFFFD")
	}
	return string(b)
}

func utf16Text(b []byte, be bool) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		if be {
			u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		} else {
			u[i] = uint16(b[2*i+1])<<8 | uint16(b[2*i])
		}
	}
	return string(utf16.Decode(u))
}

// isDateSpaceStart says whether l begins with "YYYY-MM-DD hh:" (PostgreSQL, SQL Server).
func isDateSpaceStart(l string) bool {
	return len(l) > 13 && isISOStart(l[:10]+"T") && l[10] == ' ' && l[13] == ':'
}

// ---------- PostgreSQL (3.4.2, log_line_prefix '%t:%r:%u@%d:[%p]:') ----------

var (
	rePGDuration = regexp.MustCompile(`(?s)^duration: ([\d.]+) ms\s+(?:statement|execute [^:]*|parse [^:]*|bind [^:]*): (.*)$`)
	rePGStmt     = regexp.MustCompile(`(?s)^statement: (.*)$`)
	rePGAuthFail = regexp.MustCompile(`^(?:password|Ident|peer|md5|scram-sha-256|LDAP|RADIUS|certificate) authentication failed for user "([^"]*)"`)
	rePGNoHBA    = regexp.MustCompile(`^no pg_hba\.conf entry for host "([^"]*)", user "([^"]*)"`)
	rePGConnOK   = regexp.MustCompile(`^connection authorized: user=(\S+)(?: database=(\S+))?`)
	rePGAudit    = regexp.MustCompile(`^AUDIT: (SESSION|OBJECT),\d+,\d+,([A-Z]+),([^,]*),([^,]*),([^,]*),(.*)$`)
)

// PGDefaultPrefix is the RDS default log_line_prefix, also used on the EC2 servers (3.5).
const PGDefaultPrefix = "%t:%r:%u@%d:[%p]:"

type postgres struct {
	src Source
	re  *regexp.Regexp
	ix  map[string]int
}

// pgPrefix turns a log_line_prefix into a regexp of the whole record (LA29). Escapes it does
// not know match any text up to the next literal.
func pgPrefix(prefix string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	seen := map[string]bool{}
	optional := false
	group := func(name, re string) {
		if seen[name] {
			b.WriteString(`(?:` + re + `)`)
			return
		}
		seen[name] = true
		b.WriteString(`(?P<` + name + `>` + re + `)`)
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if c != '%' || i+1 == len(prefix) {
			b.WriteString(regexp.QuoteMeta(string(c)))
			continue
		}
		i++
		switch prefix[i] {
		case 't', 'm', 'n':
			group("ts", `\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)?(?: [A-Za-z+\-0-9]+)?|\d+(?:\.\d+)?`)
		case 'r':
			group("client", `\[local\]|[^()\s]*\(\d+\)|[^:\s]*`)
		case 'h':
			group("client", `[^:\s]*`)
		case 'u':
			group("user", `[^@:]*`)
		case 'd':
			group("db", `[^:@]*`)
		case 'p':
			group("pid", `\d+`)
		case '%':
			b.WriteString(`%`)
		case 'q': // what follows is written only by session processes
			b.WriteString(`(?:`)
			optional = true
		default: // %a %c %l %s %v %x %e %q %i %b …
			b.WriteString(`.*?`)
		}
	}
	if optional {
		b.WriteString(`)?`)
	}
	b.WriteString(`\s*(?P<sev>[A-Z][A-Z0-9]*):\s+(?P<body>.*)$`)
	return regexp.Compile(b.String())
}

func pgTime(s string, loc *time.Location) (time.Time, bool) {
	if isDigits(strings.Replace(s, ".", "", 1)) && s != "" { // %n: unix epoch
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return time.Time{}, false
		}
		return time.Unix(0, int64(f*1e9)), true
	}
	for _, l := range []string{"2006-01-02 15:04:05.999999 -0700", "2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	// a zone abbreviation (log_timezone 'Asia/Seoul' writes "KST"): Go gives an abbreviation it
	// does not know offset 0, so it is resolved here
	if i := strings.LastIndexByte(s, ' '); i > 0 && isZoneAbbr(s[i+1:]) {
		if t, ok := zoneTime(s[:i], s[i+1:], loc); ok {
			return t, true
		}
	}
	for _, l := range []string{"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// zoneOffsets are fixed offsets of common zone abbreviations, for an abbreviation that is not the
// source location's (ambiguous ones such as CST and IST are left out).
var zoneOffsets = map[string]int{"UTC": 0, "GMT": 0, "KST": 9 * 3600, "JST": 9 * 3600, "HKT": 8 * 3600, "SGT": 8 * 3600,
	"AWST": 8 * 3600, "AEST": 10 * 3600, "AEDT": 11 * 3600, "CET": 3600, "CEST": 2 * 3600, "EET": 2 * 3600,
	"EEST": 3 * 3600, "BST": 3600, "EST": -5 * 3600, "EDT": -4 * 3600, "MST": -7 * 3600, "MDT": -6 * 3600,
	"PST": -8 * 3600, "PDT": -7 * 3600}

func isZoneAbbr(z string) bool {
	if len(z) < 2 || len(z) > 5 {
		return false
	}
	for _, c := range z {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

// zoneTime reads "YYYY-MM-DD hh:mm:ss[.frac]" in the zone named abbr: the source location when it
// uses that abbreviation at that time, else a known fixed offset.
func zoneTime(s, abbr string, loc *time.Location) (time.Time, bool) {
	const layout = "2006-01-02 15:04:05.999999"
	if loc != nil {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			if name, _ := t.Zone(); name == abbr {
				return t, true
			}
		}
	}
	off, ok := zoneOffsets[abbr]
	if !ok {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation(layout, s, time.FixedZone(abbr, off))
	return t, err == nil
}

// pgClient is the address of %r without its port.
func pgClient(r string) string {
	if i := strings.LastIndexByte(r, '('); i >= 0 {
		return r[:i]
	}
	return r
}

func (p *postgres) Parse(rec Record) ([]Row, bool) {
	m := p.re.FindStringSubmatch(rec.Text)
	if m == nil {
		return p.src.raw(rec), false
	}
	g := func(n string) string {
		if i, ok := p.ix[n]; ok {
			return m[i]
		}
		return ""
	}
	ts, ok := pgTime(g("ts"), p.src.Loc)
	if !ok {
		ts = rec.Time
	}
	client, user, db, sev, body, pidText := pgClient(g("client")), g("user"), g("db"), g("sev"), g("body"), g("pid")
	if user == "[unknown]" {
		user = ""
	}
	if db == "[unknown]" {
		db = ""
	}
	pid, _ := strconv.ParseUint(pidText, 10, 64)
	if sev == "LOG" {
		if d := rePGDuration.FindStringSubmatch(body); d != nil {
			ms, _ := strconv.ParseFloat(d[1], 64)
			r := &SlowRow{Meta: p.src.meta(ts, rec.Key, TableSlow), User: user, Client: client, DB: db, DurationMS: ms}
			q := strings.TrimSpace(d[2])
			r.Query, r.Truncated = Clip(q, MaxStatement)
			r.Op = firstWord(q)
			return []Row{r}, true
		}
		if s := rePGStmt.FindStringSubmatch(body); s != nil {
			q := strings.TrimSpace(s[1])
			r := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindGeneral, User: user, Client: client, DB: db,
				ConnID: pid, Op: firstWord(q)}
			r.Query, r.Truncated = Clip(q, MaxStatement)
			return []Row{r}, true
		}
		if a := rePGAudit.FindStringSubmatch(body); a != nil {
			r := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit, User: user, Client: client, DB: db,
				ConnID: pid, Op: a[3], Object: a[5]}
			r.Query, r.Truncated = Clip(strings.Trim(a[6], `"`), MaxStatement)
			return []Row{r}, true
		}
	}
	msg, cut := Clip(body, MaxLine)
	rows := []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: level(sev), Component: "postgres", Code: sev,
		Message: msg, Attrs: p.src.attrs(map[string]string{"pid": pidText, "user": user, "db": db, "client": client}),
		Truncated: cut || rec.Truncated}}
	q := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit, User: user, Client: client, DB: db, ConnID: pid}
	switch {
	case sev == "FATAL" && rePGAuthFail.MatchString(body):
		q.Op, q.Retcode, q.User = OpFailedConnect, 28, rePGAuthFail.FindStringSubmatch(body)[1]
	case sev == "FATAL" && rePGNoHBA.MatchString(body):
		h := rePGNoHBA.FindStringSubmatch(body)
		q.Op, q.Retcode, q.Client, q.User = OpFailedConnect, 28, h[1], h[2]
	case sev == "LOG" && rePGConnOK.MatchString(body):
		c := rePGConnOK.FindStringSubmatch(body)
		q.Op, q.User = "CONNECT", c[1]
		if c[2] != "" {
			q.DB = c[2]
		}
	default:
		return rows, true
	}
	q.Query, _ = Clip(body, MaxLine)
	return append(rows, q), true
}

var (
	rePGCast  = regexp.MustCompile(`('(?:[^']|'')*')::[a-zA-Z_][\w ]*`)
	rePGParam = regexp.MustCompile(`\$\d+`)
)

// ---------- SQL Server ERRORLOG and Agent log (3.3, 3.4.2) ----------

var (
	reMSSQL       = regexp.MustCompile(`(?s)^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)?)\s+(\S+)\s+(.*)$`)
	reMSSQLAgent  = regexp.MustCompile(`(?s)^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d) - ([?!+]) \[(\d+)\] (.*)$`)
	reMSSQLLogin  = regexp.MustCompile(`Login failed for user '([^']*)'\.(?:.*\[CLIENT: ([^\]]*)\])?`)
	reMSSQLErrNum = regexp.MustCompile(`^Error: (\d+), Severity: (\d+), State: (\d+)`)
)

type mssqlError struct {
	src   Source
	agent bool
}

func (p *mssqlError) Parse(rec Record) ([]Row, bool) {
	if p.agent {
		if m := reMSSQLAgent.FindStringSubmatch(rec.Text); m != nil {
			ts, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], p.src.Loc)
			if err != nil {
				ts = rec.Time
			}
			lv := map[string]string{"!": "error", "?": "info", "+": "warning"}[m[2]]
			msg, cut := Clip(m[4], MaxLine)
			return []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: lv, Component: "sqlagent", Code: m[3],
				Message: msg, Attrs: p.src.attrs(nil), Truncated: cut || rec.Truncated}}, true
		}
	}
	m := reMSSQL.FindStringSubmatch(rec.Text)
	if m == nil {
		return p.src.raw(rec), false
	}
	ts, err := time.ParseInLocation("2006-01-02 15:04:05.99", m[1], p.src.Loc)
	if err != nil {
		ts = rec.Time
	}
	body := m[3]
	lv, code := "info", ""
	if e := reMSSQLErrNum.FindStringSubmatch(body); e != nil {
		code = e[1]
		sev, _ := strconv.Atoi(e[2])
		switch {
		case sev >= 17:
			lv = "error"
		case sev >= 11:
			lv = "warning"
		}
	}
	msg, cut := Clip(body, MaxLine)
	rows := []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: lv, Component: m[2], Code: code, Message: msg,
		Attrs: p.src.attrs(nil), Truncated: cut || rec.Truncated}}
	if l := reMSSQLLogin.FindStringSubmatch(body); l != nil {
		q := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit, Op: OpFailedConnect, User: l[1],
			Client: l[2], Retcode: 18456}
		q.Query, _ = Clip(body, MaxLine)
		rows = append(rows, q)
	}
	return rows, true
}

// mssqlAudit reads one row of msdb.dbo.rds_fn_get_audit_file as JSON (3.4.2, LA31).
type mssqlAudit struct{ src Source }

type mssqlAuditRow struct {
	EventTime   string `json:"event_time"`
	ActionID    string `json:"action_id"`
	Succeeded   bool   `json:"succeeded"`
	SessionID   uint64 `json:"session_id"`
	Principal   string `json:"server_principal_name"`
	Database    string `json:"database_name"`
	Object      string `json:"object_name"`
	Statement   string `json:"statement"`
	ClientIP    string `json:"client_ip"`
	Application string `json:"application_name"`
}

func (p *mssqlAudit) Parse(rec Record) ([]Row, bool) {
	var a mssqlAuditRow
	if err := json.Unmarshal([]byte(rec.Text), &a); err != nil {
		return p.src.raw(rec), false
	}
	ts, err := time.ParseInLocation("2006-01-02 15:04:05.9999999", strings.TrimSpace(a.EventTime), time.UTC)
	if err != nil {
		ts = rec.Time
	}
	op := strings.TrimSpace(a.ActionID)
	switch op {
	case "LGIF":
		op = OpFailedConnect
	case "LGIS":
		op = "CONNECT"
	case "LGO":
		op = "DISCONNECT"
	}
	r := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit, User: a.Principal, Client: a.ClientIP,
		ConnID: a.SessionID, Op: op, DB: a.Database, Object: a.Object}
	if !a.Succeeded {
		r.Retcode = 1
		if op == OpFailedConnect {
			r.Retcode = 18456
		}
	}
	r.Query, r.Truncated = Clip(a.Statement, MaxStatement)
	return []Row{r}, true
}

// ---------- syslog (/var/log/messages) ----------

var (
	reSyslog      = regexp.MustCompile(`(?s)^([A-Z][a-z]{2} [ \d]\d \d\d:\d\d:\d\d) (\S+) ([^:\[]+)(?:\[(\d+)\])?: (.*)$`)
	reSyslogStart = regexp.MustCompile(`^[A-Z][a-z]{2} [ \d]\d \d\d:\d\d:\d\d `)
	reSyslogISO   = regexp.MustCompile(`(?s)^(\d{4}-\d\d-\d\dT\S+) (\S+) ([^:\[]+)(?:\[(\d+)\])?: (.*)$`)
)

type syslog struct{ src Source }

func (p *syslog) Parse(rec Record) ([]Row, bool) {
	var ts time.Time
	m := reSyslogISO.FindStringSubmatch(rec.Text)
	if m != nil {
		t, err := time.Parse(time.RFC3339Nano, m[1])
		if err != nil {
			return p.src.raw(rec), false
		}
		ts = t
	} else if m = reSyslog.FindStringSubmatch(rec.Text); m != nil {
		// no year: the read time's year, or the year before when that would be in the future
		ref := rec.Time
		if ref.IsZero() {
			ref = time.Now()
		}
		t, err := time.ParseInLocation("2006 Jan _2 15:04:05", strconv.Itoa(ref.Year())+" "+m[1], p.src.Loc)
		if err != nil {
			return p.src.raw(rec), false
		}
		if t.After(ref.Add(24 * time.Hour)) {
			t = t.AddDate(-1, 0, 0)
		}
		ts = t
	} else {
		return p.src.raw(rec), false
	}
	msg, cut := Clip(m[5], MaxLine)
	attrs := map[string]string{"host": m[2]}
	if m[4] != "" {
		attrs["pid"] = m[4]
	}
	return []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: "info", Component: m[3], Message: msg,
		Attrs: p.src.attrs(attrs), Truncated: cut || rec.Truncated}}, true
}

// ---------- Windows event XML (CloudWatch agent event_format: xml, LA27) ----------

type winEvent struct {
	System struct {
		Provider struct {
			Name string `xml:"Name,attr"`
		} `xml:"Provider"`
		EventID     string `xml:"EventID"`
		Level       int    `xml:"Level"`
		TimeCreated struct {
			SystemTime string `xml:"SystemTime,attr"`
		} `xml:"TimeCreated"`
		RecordID string `xml:"EventRecordID"`
		Channel  string `xml:"Channel"`
		Computer string `xml:"Computer"`
	} `xml:"System"`
	Data []struct {
		Name  string `xml:"Name,attr"`
		Value string `xml:",chardata"`
	} `xml:"EventData>Data"`
	Message string `xml:"RenderingInfo>Message"`
}

type windowsXML struct{ src Source }

func (p *windowsXML) Parse(rec Record) ([]Row, bool) {
	var e winEvent
	if err := xml.Unmarshal([]byte(rec.Text), &e); err != nil {
		return p.src.raw(rec), false
	}
	ts, err := time.Parse(time.RFC3339Nano, e.System.TimeCreated.SystemTime)
	if err != nil {
		ts = rec.Time
	}
	lv := map[int]string{1: "fatal", 2: "error", 3: "warning", 4: "info", 0: "info", 5: "debug"}[e.System.Level]
	msg := e.Message
	attrs := map[string]string{"channel": e.System.Channel, "record_id": e.System.RecordID, "computer": e.System.Computer}
	var data []string
	for _, d := range e.Data {
		if d.Name != "" {
			attrs["data."+d.Name] = d.Value
		} else if d.Value != "" {
			data = append(data, d.Value)
		}
	}
	if msg == "" {
		msg = strings.Join(data, " ")
	}
	msg, cut := Clip(msg, MaxLine)
	key := rec.Key
	if e.System.RecordID != "" {
		key = e.System.Channel + ":" + e.System.RecordID // 6.3: host, channel, EventRecordID
	}
	rows := []Row{&LogRow{Meta: p.src.meta(ts, key, TableLogs), Level: lv, Component: e.System.Provider.Name,
		Code: e.System.EventID, Message: msg, Attrs: p.src.attrs(attrs), Truncated: cut || rec.Truncated}}
	if e.System.Channel == "Security" && e.System.EventID == "4625" { // a failed Windows logon (log-collection 12)
		user := attrs["data.TargetUserName"]
		if d := attrs["data.TargetDomainName"]; d != "" && d != "-" && user != "" {
			user = d + `\` + user
		}
		client := attrs["data.IpAddress"]
		if client == "-" {
			client = ""
		}
		q := &QueryRow{Meta: p.src.meta(ts, key, TableQuery), Kind: KindAudit, Op: OpFailedConnect, User: user,
			Client: client, Retcode: 4625, Object: attrs["data.LogonType"]}
		q.Query, _ = Clip("logon failure "+attrs["data.Status"]+" "+attrs["data.SubStatus"]+" via "+attrs["data.LogonProcessName"], MaxLine)
		rows = append(rows, q)
	}
	return rows, true
}

// ---------- text: each record as it is, at the read time ----------

// ---------- AWS DMS task log ----------
//
// A DMS task writes lines like
//
//	2026-12-30T01:02:03 [SOURCE_CAPTURE  ]I:  Read next binary log event failed [1020403]  (mysql_endpoint_capture.c:3029)
//
// newer versions with microseconds after a colon (2026-12-30T01:02:03:123456), some with a thread
// id in front. The time is UTC. The letter is the level: E error, W warning, I info, D debug,
// T trace (kept as debug). A DMS error code in brackets goes to code, the source location to
// attrs.at. A line in another shape is kept whole (parse: failed).

var reDMS = regexp.MustCompile(`^(?:\[?\d+\]?:?\s+)?(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:[.:](\d{1,9}))?Z?\s+\[([A-Za-z0-9_]+)\s*\]\s*([EWIDTF])\s*:\s?(.*)$`)

// reDMSTail is the end of a DMS message: an optional error code and the source location.
var reDMSTail = regexp.MustCompile(`\s*(?:\[(\d{5,8})\])?\s*\(([A-Za-z0-9_./-]+\.[a-z]+:\d+)\)\s*$`)

// isDMSStart says whether line begins a DMS record.
func isDMSStart(l string) bool { return reDMS.MatchString(l) }

type dmsTask struct{ src Source }

func (p *dmsTask) Parse(rec Record) ([]Row, bool) {
	first, rest, _ := strings.Cut(rec.Text, "\n")
	m := reDMS.FindStringSubmatch(strings.TrimRight(first, "\r"))
	if m == nil {
		return p.src.raw(rec), false
	}
	ts, err := time.ParseInLocation("2006-01-02T15:04:05", m[1], time.UTC)
	if err != nil {
		return p.src.raw(rec), false
	}
	if f := m[2]; f != "" {
		ns, _ := strconv.Atoi((f + "000000000")[:9])
		ts = ts.Add(time.Duration(ns))
	}
	lv := level(m[4])
	if m[4] == "T" {
		lv = "debug"
	}
	msg, code := strings.TrimSpace(m[5]), ""
	var attrs map[string]string
	if t := reDMSTail.FindStringSubmatchIndex(msg); t != nil {
		if t[2] >= 0 {
			code = msg[t[2]:t[3]]
		}
		attrs = map[string]string{"at": msg[t[4]:t[5]]}
		msg = strings.TrimSpace(msg[:t[0]])
	}
	if rest != "" {
		msg += "\n" + rest
	}
	msg, cut := Clip(msg, MaxLine)
	return []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: lv, Component: m[3], Code: code, Message: msg,
		Attrs: p.src.attrs(attrs), Truncated: cut || rec.Truncated}}, true
}

type text struct{ src Source }

func (p *text) Parse(rec Record) ([]Row, bool) {
	t := rec.Time
	if t.IsZero() {
		t = time.Now()
	}
	msg, cut := Clip(rec.Text, MaxLine)
	return []Row{&LogRow{Meta: p.src.meta(t, rec.Key, TableLogs), Message: msg, Attrs: p.src.attrs(nil),
		Truncated: cut || rec.Truncated}}, true
}

// attrs adds the source's fixed attributes (rds_instance, cluster, service) to a row's.
func (s Source) attrs(m map[string]string) map[string]string {
	if len(s.Attrs) == 0 {
		return m
	}
	if m == nil {
		m = map[string]string{}
	}
	for k, v := range s.Attrs {
		if _, ok := m[k]; !ok {
			m[k] = v
		}
	}
	return m
}
