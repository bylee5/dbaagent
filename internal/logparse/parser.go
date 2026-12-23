package logparse

import (
	"fmt"
	"strings"
	"time"
)

// Formats a parser understands. Local sources use their source name's format (3.2).
const (
	FormatMySQLError   = "mysql_error"
	FormatMySQLSlow    = "mysql_slow"
	FormatMySQLGeneral = "mysql_general"
	FormatMySQLAudit   = "mysql_audit"
	FormatMongod       = "mongod"
	FormatJournal      = "journal"
)

// Source says where records come from; it fills the common columns.
type Source struct {
	Env     string
	Host    string
	Engine  string
	Name    string // source column: mysql_error, journal:system, cw:<name> …
	Format  string
	Managed bool
	// Loc is the zone of timestamps that carry no offset (server_audit). nil means UTC.
	Loc *time.Location
}

// FormatOf is the format of a local source name.
func FormatOf(source string) string {
	if strings.HasPrefix(source, "journal:") {
		return FormatJournal
	}
	return source
}

// Record is one framed record.
type Record struct {
	// Key identifies the record within the source for row_id (6.3): "<dev>:<inode>:<offset>" for
	// a file, the cursor for the journal, the eventId for CloudWatch.
	Key       string
	Text      string
	Time      time.Time // used when the record has no time of its own
	Truncated bool      // the framer dropped lines past MaxRecord
}

// Parser turns records of one source into rows.
type Parser interface {
	// Parse returns the rows of rec. ok is false when the record did not match the format; rows
	// then holds one logs row with the raw text so nothing is lost.
	Parse(rec Record) (rows []Row, ok bool)
}

// NewParser returns the parser of src.Format.
func NewParser(src Source) (Parser, error) {
	if src.Loc == nil {
		src.Loc = time.UTC
	}
	switch src.Format {
	case FormatMySQLError:
		return &mysqlError{src: src}, nil
	case FormatMySQLSlow:
		return &mysqlSlow{src: src}, nil
	case FormatMySQLGeneral:
		return &mysqlGeneral{src: src, conns: map[uint64]*genConn{}}, nil
	case FormatMySQLAudit:
		return &mysqlAudit{src: src}, nil
	case FormatMongod:
		return &mongod{src: src}, nil
	case FormatJournal:
		return &journal{src: src, system: src.Name == "journal:system"}, nil
	}
	return nil, fmt.Errorf("logparse: unknown format %q", src.Format)
}

// meta fills the common columns of a row.
func (s Source) meta(ts time.Time, key, table string) Meta {
	return Meta{TS: Time{ts.UTC()}, Env: s.Env, Host: s.Host, Managed: s.Managed, Engine: s.Engine,
		Source: s.Name, RowID: RowID(s.Host, s.Name, key, table)}
}

// raw is the fallback row of a record that did not parse.
func (s Source) raw(rec Record) []Row {
	msg, cut := Clip(rec.Text, MaxLine)
	t := rec.Time
	if t.IsZero() {
		t = time.Now()
	}
	return []Row{&LogRow{Meta: s.meta(t, rec.Key, TableLogs), Message: msg,
		Attrs: map[string]string{"parse": "failed"}, Truncated: cut || rec.Truncated}}
}

// MaxRecord bounds the text a framer keeps for one record: a statement and its header.
const MaxRecord = MaxStatement + MaxLine

// Frame is one record a Framer completed.
type Frame struct {
	Text      string
	Offset    int64 // byte offset of the record's first line
	Truncated bool
}

// Framer groups lines into records.
type Framer struct {
	starts func(prev, line string) bool
	b      strings.Builder
	off    int64
	prev   string
	open   bool
	cut    bool
}

// NewFramer returns the framer of a format.
func NewFramer(format string) *Framer {
	f := &Framer{starts: func(string, string) bool { return true }}
	switch format {
	case FormatMySQLError:
		f.starts = func(_, l string) bool { return isISOStart(l) }
	case FormatMySQLGeneral:
		f.starts = func(_, l string) bool { return isISOStart(l) || isMySQLHeader(l) }
	case FormatMySQLSlow:
		f.starts = func(prev, l string) bool {
			switch {
			case strings.HasPrefix(l, "# Time:"), isMySQLHeader(l):
				return true
			case strings.HasPrefix(l, "# User@Host:"):
				return !strings.HasPrefix(prev, "# Time:")
			}
			return false
		}
	}
	return f
}

// Push adds one line (without its newline) that starts at byte offset off. It returns the record
// the line closed, if any.
func (f *Framer) Push(line string, off int64) (Frame, bool) {
	if !f.open {
		f.begin(line, off)
		return Frame{}, false
	}
	if f.starts(f.prev, line) {
		fr := f.take()
		f.begin(line, off)
		return fr, true
	}
	if f.b.Len()+1+len(line) > MaxRecord {
		f.cut = true
	} else {
		f.b.WriteByte('\n')
		f.b.WriteString(line)
	}
	f.prev = line
	return Frame{}, false
}

// Flush returns the open record, as when no line has followed it for a while (4.2).
func (f *Framer) Flush() (Frame, bool) {
	if !f.open {
		return Frame{}, false
	}
	return f.take(), true
}

// Pending says whether a record is open.
func (f *Framer) Pending() bool { return f.open }

// PendingOffset is the offset of the open record: where to start again after a restart.
func (f *Framer) PendingOffset() int64 { return f.off }

func (f *Framer) begin(line string, off int64) {
	f.b.Reset()
	f.cut = false
	if len(line) > MaxRecord {
		line, f.cut = Clip(line, MaxRecord)
	}
	f.b.WriteString(line)
	f.off, f.prev, f.open = off, line, true
}

func (f *Framer) take() Frame {
	fr := Frame{Text: f.b.String(), Offset: f.off, Truncated: f.cut}
	f.b.Reset()
	f.open, f.cut, f.prev = false, false, ""
	return fr
}

// isISOStart says whether l begins with "YYYY-MM-DDT".
func isISOStart(l string) bool {
	if len(l) < 11 || l[4] != '-' || l[7] != '-' || l[10] != 'T' {
		return false
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if l[i] < '0' || l[i] > '9' {
			return false
		}
	}
	return true
}

// isMySQLHeader says whether l is one of the three lines mysqld writes when it opens the general
// or slow log.
func isMySQLHeader(l string) bool {
	return strings.HasPrefix(l, "Tcp port:") || strings.HasPrefix(l, "Time                 Id Command") ||
		(strings.HasPrefix(l, "/") && strings.Contains(l, ", Version: ") && strings.HasSuffix(l, "started with:"))
}

// level maps engine words to the levels the logs table uses: fatal, error, warning, info, debug.
func level(s string) string {
	switch strings.ToLower(s) {
	case "f", "fatal", "emerg", "alert", "crit", "critical", "panic":
		return "fatal"
	case "e", "error", "err":
		return "error"
	case "w", "warning", "warn":
		return "warning"
	case "i", "note", "system", "info", "notice", "log", "information", "informational":
		return "info"
	}
	if strings.HasPrefix(strings.ToLower(s), "d") {
		return "debug"
	}
	return strings.ToLower(s)
}
