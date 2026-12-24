package logparse

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// mongod reads the one-line JSON log of MongoDB 4.4+ (3.2). Every line goes to logs; "Slow query"
// (id 51803) also goes to slow_queries and a failed login (11.4) to query_events.
type mongod struct{ src Source }

type mongoLine struct {
	T struct {
		Date string `json:"$date"`
	} `json:"t"`
	S    string                     `json:"s"`
	C    string                     `json:"c"`
	ID   int64                      `json:"id"`
	Ctx  string                     `json:"ctx"`
	Msg  string                     `json:"msg"`
	Attr map[string]json.RawMessage `json:"attr"`
}

// Log ids with a meaning here.
const (
	mongoSlowQuery      = 51803
	mongoAuthFailed     = 20249   // "Authentication failed" (MongoDB 4.4–6.x)
	mongoFailedToAuthen = 5286307 // "Failed to authenticate" (7.0+)
)

func (p *mongod) Parse(rec Record) ([]Row, bool) {
	var l mongoLine
	if err := json.Unmarshal([]byte(rec.Text), &l); err != nil || l.T.Date == "" {
		return p.src.raw(rec), false
	}
	ts, err := time.Parse(time.RFC3339Nano, l.T.Date)
	if err != nil {
		return p.src.raw(rec), false
	}
	attrs := map[string]string{}
	if l.Ctx != "" {
		attrs["ctx"] = l.Ctx
	}
	for k, v := range l.Attr {
		s, _ := Clip(rawText(v), 8<<10)
		attrs[k] = s
	}
	msg, cut := Clip(l.Msg, MaxLine)
	rows := []Row{&LogRow{Meta: p.src.meta(ts, rec.Key, TableLogs), Level: level(l.S), Component: l.C,
		Code: strconv.FormatInt(l.ID, 10), Message: msg, Norm: Norm{Fingerprint: MongoMessagePrint(l.Msg, l.Attr)},
		Attrs: attrs, Truncated: cut || rec.Truncated}}
	switch l.ID {
	case mongoSlowQuery:
		rows = append(rows, p.slow(ts, rec, l.Attr))
	case mongoAuthFailed, mongoFailedToAuthen:
		rows = append(rows, p.authFail(ts, rec, l))
	}
	return rows, true
}

func (p *mongod) slow(ts time.Time, rec Record, a map[string]json.RawMessage) Row {
	r := &SlowRow{Meta: p.src.meta(ts, rec.Key, TableSlow), NS: attrString(a, "ns"), Client: attrString(a, "remote"),
		Plan: attrString(a, "planSummary"), Op: attrString(a, "type")}
	if i := strings.IndexByte(r.NS, '.'); i > 0 {
		r.DB = r.NS[:i]
	} else {
		r.DB = r.NS
	}
	r.DurationMS = attrFloat(a, "durationMillis")
	r.RowsSent = uint64(attrFloat(a, "nreturned"))
	r.RowsExamined = uint64(attrFloat(a, "docsExamined"))
	r.KeysExamined = uint64(attrFloat(a, "keysExamined"))
	if cmd, ok := a["command"]; ok {
		if op := firstKey(cmd); op != "" {
			r.Op = op
		}
		r.Query, r.Truncated = Clip(string(cmd), MaxStatement)
	}
	r.Truncated = r.Truncated || rec.Truncated
	return r
}

func (p *mongod) authFail(ts time.Time, rec Record, l mongoLine) Row {
	a := l.Attr
	r := &QueryRow{Meta: p.src.meta(ts, rec.Key, TableQuery), Kind: KindAudit, Op: OpFailedConnect,
		User:   first(attrString(a, "user"), attrString(a, "principalName")),
		DB:     first(attrString(a, "db"), attrString(a, "authenticationDatabase")),
		Client: first(attrString(a, "client"), attrString(a, "remote")), Retcode: 18}
	if n, ok := a["result"]; ok {
		if v, err := strconv.ParseInt(string(n), 10, 32); err == nil {
			r.Retcode = int32(v)
		}
	}
	if c, ok := strings.CutPrefix(l.Ctx, "conn"); ok {
		r.ConnID, _ = strconv.ParseUint(c, 10, 64)
	}
	r.Object = attrString(a, "mechanism")
	r.Query, _ = Clip(attrString(a, "error"), MaxLine)
	return r
}

// rawText is a JSON value as text: a string without its quotes, anything else as JSON.
func rawText(v json.RawMessage) string {
	if len(v) > 0 && v[0] == '"' {
		var s string
		if json.Unmarshal(v, &s) == nil {
			return s
		}
	}
	return string(v)
}

func attrString(a map[string]json.RawMessage, k string) string {
	v, ok := a[k]
	if !ok {
		return ""
	}
	return rawText(v)
}

func attrFloat(a map[string]json.RawMessage, k string) float64 {
	v, ok := a[k]
	if !ok {
		return 0
	}
	f, _ := strconv.ParseFloat(string(v), 64)
	return f
}

// firstKey is the first key of a JSON object: a command's name.
func firstKey(raw json.RawMessage) string {
	d := json.NewDecoder(strings.NewReader(string(raw)))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return ""
	}
	t, err := d.Token()
	if err != nil {
		return ""
	}
	k, _ := t.(string)
	return k
}

func first(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}
