package parse

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// DocPage is one sample of a MongoDB capture file: a TS line, then one relaxed Extended JSON
// document (or array) on the next line (docs/diag.md E2).
type DocPage struct {
	TS  time.Time
	Doc json.RawMessage // nil when the page held no valid JSON
}

// EJSONPages reads a MongoDB capture file. A page whose JSON does not parse keeps a nil Doc,
// so one broken sample does not hide the rest.
func EJSONPages(r io.Reader) ([]DocPage, error) {
	pages, err := SplitPages(r)
	if err != nil {
		return nil, err
	}
	out := make([]DocPage, 0, len(pages))
	for _, p := range pages {
		body := strings.TrimSpace(strings.Join(p.Lines, "\n"))
		dp := DocPage{TS: p.TS}
		if body != "" && json.Valid([]byte(body)) {
			dp.Doc = json.RawMessage(body)
		}
		if body != "" || !p.TS.IsZero() {
			out = append(out, dp)
		}
	}
	return out, nil
}

// MaxSeries caps how many distinct paths ServerStatusSeries keeps.
const MaxSeries = 20000

// ServerStatusSeries reads the serverstatus file into one series per numeric leaf, named by its
// dotted path ("connections.active", "wiredTiger.cache.bytes currently in the cache"). Array
// elements are skipped. Booleans count as 0 and 1. Extended JSON numbers ($numberLong,
// $numberDouble, $numberInt) and dates ($date, as Unix seconds) are read.
func ServerStatusSeries(r io.Reader) (*Series, error) {
	pages, err := EJSONPages(r)
	if err != nil {
		return nil, err
	}
	s := newSeries()
	for _, p := range pages {
		s.add(p.TS)
		if p.Doc == nil {
			continue
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(p.Doc))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			continue
		}
		flatten("", v, 0, func(path string, f float64) {
			if _, ok := s.Values[path]; ok || len(s.Names) < MaxSeries {
				s.set(path, f)
			}
		})
	}
	return s, nil
}

const maxDepth = 32

func flatten(prefix string, v any, depth int, fn func(string, float64)) {
	if depth > maxDepth {
		return
	}
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			fn(prefix, f)
		}
	case bool:
		if x {
			fn(prefix, 1)
		} else {
			fn(prefix, 0)
		}
	case map[string]any:
		if f, ok := ejsonNumber(x); ok {
			fn(prefix, f)
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, x[k], depth+1, fn)
		}
	}
}

// ejsonNumber reads {"$numberLong": "1"} and friends, and {"$date": ...} as Unix seconds.
func ejsonNumber(m map[string]any) (float64, bool) {
	if len(m) != 1 {
		return 0, false
	}
	for k, v := range m {
		switch k {
		case "$numberLong", "$numberInt", "$numberDouble", "$numberDecimal":
			s, ok := v.(string)
			if !ok {
				return 0, false
			}
			var f float64
			if err := json.Unmarshal([]byte(s), &f); err != nil {
				switch s {
				case "Infinity":
					return math.Inf(1), true
				case "-Infinity":
					return math.Inf(-1), true
				}
				return 0, false
			}
			return f, true
		case "$date":
			switch d := v.(type) {
			case string:
				t, err := time.Parse(time.RFC3339Nano, d)
				if err != nil {
					return 0, false
				}
				return float64(t.UnixNano()) / 1e9, true
			case map[string]any:
				if f, ok := ejsonNumber(d); ok {
					return f / 1000, true
				}
			case json.Number:
				f, err := d.Float64()
				return f / 1000, err == nil
			}
		}
	}
	return 0, false
}

// MongoPresets are the serverStatus graphs of the detail page (docs/diag.md 9.3). A path a
// server version lacks is left out of the graph.
var MongoPresets = []Preset{
	{"Connections", []string{"connections.current", "connections.active"}},
	{"Opcounters", []string{"opcounters.insert", "opcounters.query", "opcounters.update", "opcounters.delete", "opcounters.getmore", "opcounters.command"}},
	{"Queue", []string{"globalLock.currentQueue.total", "globalLock.currentQueue.readers", "globalLock.currentQueue.writers", "globalLock.activeClients.total"}},
	{"Tickets", []string{"queues.execution.read.normalPriority.out|queues.execution.read.out", "queues.execution.write.normalPriority.out|queues.execution.write.out"}},
	{"WiredTiger_cache", []string{"wiredTiger.cache.bytes currently in the cache", "wiredTiger.cache.tracked dirty bytes in the cache"}},
	{"Network", []string{"network.bytesIn", "network.bytesOut"}},
}

// mongoCounters are the preset paths drawn as a change per second.
var mongoCounterPrefixes = []string{"opcounters.", "network.bytes"}

// MongoCounter reports whether a serverStatus path is a counter drawn as a change.
func MongoCounter(path string) bool {
	for _, p := range mongoCounterPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// Op is one entry of $currentOp, reduced to what the detail page shows.
type Op struct {
	Opid           string  `json:"opid"`
	Desc           string  `json:"desc"` // conn56, Checkpointer
	Type           string  `json:"type"`
	Active         bool    `json:"active"`
	Op             string  `json:"op"`
	NS             string  `json:"ns"`
	Client         string  `json:"client"`
	User           string  `json:"user"`
	Secs           float64 `json:"secs"` // microsecs_running, or secs_running
	PlanSummary    string  `json:"plan_summary"`
	WaitingForLock bool    `json:"waiting_for_lock"`
	NumYields      int64   `json:"num_yields"`
	Background     bool    `json:"background"` // not a client's work: an internal thread, or a hello/isMaster waiting for a topology change
	Command        string  `json:"command"`    // the command without driver fields (lsid, $clusterTime, ...), compact JSON, at most 4 KiB
}

// OpPage is the currentOp list of one sample.
type OpPage struct {
	TS  time.Time `json:"ts"`
	Ops []Op      `json:"ops"`
}

// awaitableHello reports a hello or isMaster that waits up to maxAwaitTimeMS for a topology
// change. Drivers and members keep one running all the time, so it is not a slow operation.
func awaitableHello(cmd map[string]json.RawMessage) bool {
	if cmd == nil || cmd["maxAwaitTimeMS"] == nil {
		return false
	}
	return cmd["hello"] != nil || cmd["isMaster"] != nil || cmd["ismaster"] != nil
}

// MaxCommand is the longest command text an Op keeps.
const MaxCommand = 4 << 10

// CurrentOps reads the currentop file. Ops are sorted by running time, longest first.
func CurrentOps(r io.Reader) ([]OpPage, error) {
	pages, err := EJSONPages(r)
	if err != nil {
		return nil, err
	}
	out := make([]OpPage, 0, len(pages))
	for _, p := range pages {
		op := OpPage{TS: p.TS}
		var raw []map[string]json.RawMessage
		if p.Doc != nil && json.Unmarshal(p.Doc, &raw) == nil {
			for _, m := range raw {
				op.Ops = append(op.Ops, readOp(m))
			}
		}
		sort.SliceStable(op.Ops, func(i, j int) bool { return op.Ops[i].Secs > op.Ops[j].Secs })
		out = append(out, op)
	}
	return out, nil
}

func readOp(m map[string]json.RawMessage) Op {
	str := func(k string) string {
		var s string
		if json.Unmarshal(m[k], &s) == nil {
			return s
		}
		return ""
	}
	num := func(k string) (float64, bool) {
		var v any
		dec := json.NewDecoder(bytes.NewReader(m[k]))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			return 0, false
		}
		switch x := v.(type) {
		case json.Number:
			f, err := x.Float64()
			return f, err == nil
		case map[string]any:
			return ejsonNumber(x)
		}
		return 0, false
	}
	flag := func(k string) bool {
		var b bool
		return json.Unmarshal(m[k], &b) == nil && b
	}
	o := Op{Desc: str("desc"), Type: str("type"), Active: flag("active"), Op: str("op"), NS: str("ns"),
		Client: str("client"), PlanSummary: str("planSummary"), WaitingForLock: flag("waitingForLock")}
	var long struct {
		N string `json:"$numberLong"`
	}
	switch raw := strings.TrimSpace(string(m["opid"])); {
	case str("opid") != "":
		o.Opid = str("opid")
	case json.Unmarshal(m["opid"], &long) == nil && long.N != "":
		o.Opid = long.N
	default:
		if _, ok := num("opid"); ok {
			o.Opid = raw
		}
	}
	if us, ok := num("microsecs_running"); ok {
		o.Secs = us / 1e6
	} else if s, ok := num("secs_running"); ok {
		o.Secs = s
	}
	if y, ok := num("numYields"); ok {
		o.NumYields = int64(y)
	}
	var users []struct {
		User string `json:"user"`
		DB   string `json:"db"`
	}
	if json.Unmarshal(m["effectiveUsers"], &users) == nil && len(users) > 0 {
		o.User = users[0].User + "@" + users[0].DB
	}
	var cmd map[string]json.RawMessage
	if json.Unmarshal(m["command"], &cmd) == nil {
		for _, k := range []string{"lsid", "$clusterTime", "$readPreference", "$db", "$audit", "$client", "$configTime", "$topologyTime"} {
			delete(cmd, k)
		}
		if b, err := json.Marshal(cmd); err == nil {
			o.Command = string(b)
		}
	}
	o.Background = o.Type != "op" || !strings.HasPrefix(o.Desc, "conn") || awaitableHello(cmd)
	if len(o.Command) > MaxCommand {
		o.Command = strings.ToValidUTF8(o.Command[:MaxCommand], "") + "..."
	}
	return o
}
