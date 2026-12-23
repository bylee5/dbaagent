package logparse

import (
	"encoding/json"
	"strconv"
	"time"
)

// journal reads `journalctl -o json` lines (3.2). journal:system keeps only kernel messages,
// priority warning and above, unit start/stop/failure and auth (facility 4 and 10) (LA20, 15.5);
// other journal sources (journal:dba-agent) keep every line the reader selected.
type journal struct {
	src    Source
	system bool
}

func (p *journal) Parse(rec Record) ([]Row, bool) {
	var e map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rec.Text), &e); err != nil {
		return p.src.raw(rec), false
	}
	us, err := strconv.ParseInt(attrString(e, "__REALTIME_TIMESTAMP"), 10, 64)
	if err != nil {
		return p.src.raw(rec), false
	}
	prio, perr := strconv.Atoi(attrString(e, "PRIORITY"))
	if perr != nil {
		prio = 6
	}
	ident := first(attrString(e, "SYSLOG_IDENTIFIER"), attrString(e, "_COMM"))
	unit := first(attrString(e, "UNIT"), attrString(e, "USER_UNIT"), attrString(e, "_SYSTEMD_UNIT"))
	transport := attrString(e, "_TRANSPORT")
	if p.system && !journalKeep(prio, ident, transport, attrString(e, "SYSLOG_FACILITY"), attrString(e, "UNIT")) {
		return nil, true
	}
	key := first(attrString(e, "__CURSOR"), rec.Key)
	msg, cut := Clip(journalMessage(e["MESSAGE"]), MaxLine)
	attrs := map[string]string{"priority": strconv.Itoa(prio)}
	for k, v := range map[string]string{"unit": unit, "pid": attrString(e, "_PID"), "transport": transport} {
		if v != "" {
			attrs[k] = v
		}
	}
	r := &LogRow{Meta: p.src.meta(time.UnixMicro(us), key, TableLogs), Level: journalLevel(prio), Component: ident,
		Code: attrString(e, "MESSAGE_ID"), Message: msg, Attrs: attrs, Truncated: cut || rec.Truncated}
	return []Row{r}, true
}

func journalKeep(prio int, ident, transport, facility, unit string) bool {
	switch {
	case transport == "kernel", prio <= 4, facility == "4", facility == "10":
		return true
	case ident == "systemd" && unit != "":
		return true // a unit started, stopped or failed
	}
	return false
}

func journalLevel(p int) string {
	switch {
	case p <= 2:
		return "fatal"
	case p == 3:
		return "error"
	case p == 4:
		return "warning"
	case p <= 6:
		return "info"
	}
	return "debug"
}

// journalMessage reads MESSAGE, which journalctl writes as an array of bytes when it is not UTF-8.
func journalMessage(v json.RawMessage) string {
	if len(v) > 0 && v[0] == '[' {
		var b []byte
		var ints []int
		if json.Unmarshal(v, &ints) == nil {
			b = make([]byte, len(ints))
			for i, n := range ints {
				b[i] = byte(n)
			}
			return string(b)
		}
	}
	return rawText(v)
}
