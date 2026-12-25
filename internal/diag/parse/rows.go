package parse

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// Rows of the ClickHouse diag tables (docs/diag.md 6.2, v2.0): what a bundle holds, read once
// when it is received. Values are kept as collected: a counter's rate per second, a preset or a
// verdict is the analysis system's work.

// Session is one row of diag_sessions: a processlist entry, an InnoDB transaction, a lock wait
// or a MongoDB operation, at one sample.
type Session struct {
	TS          time.Time
	Kind        string // processlist, innodb_trx, lock_wait, currentop
	SID         string // thread id, opid
	User        string
	Client      string
	DB          string
	Command     string
	State       string
	TimeSec     float64
	Waiting     bool   // waits for a lock
	BlockingSID string // lock_wait: the thread holding the lock
	Plan        string // MongoDB planSummary
	Query       string // the statement as collected (64 KiB at most)
	Attrs       map[string]string
}

// Point is one value of diag_status (name) or diag_os (metric) at one sample.
type Point struct {
	TS    time.Time
	Name  string
	Value float64
}

// MaxSessionQuery is the longest statement a Session keeps.
const MaxSessionQuery = 64 << 10

// SessionKinds maps a bundle file kind to the diag_sessions kind it fills.
var SessionKinds = map[string]string{"processlist": "processlist", "innodb-trx": "innodb_trx", "lock-waits": "lock_wait", "currentop": "currentop",
	"pg-activity": "pg_activity", "pg-lock-waits": "pg_lock_wait"}

// StatusKinds are the files whose values go to diag_status.
var StatusKinds = map[string]bool{"mysqladmin": true, "serverstatus": true, "pgstat": true}

// OSKinds are the files whose values go to diag_os.
var OSKinds = map[string]bool{"procstat": true, "meminfo": true, "procvmstat": true, "diskstats": true, "netdev": true,
	"netsnmp": true, "loadavg": true}

// fillTimes gives samples without a time (pt-stalk mysqladmin) one second each from start.
func fillTimes(ts []time.Time, start time.Time) {
	for i := range ts {
		if ts[i].IsZero() {
			ts[i] = start.Add(time.Duration(i) * time.Second)
		}
	}
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Sessions reads processlist, innodb-trx, lock-waits or currentop. start dates pages without
// a TS line.
func Sessions(kind string, r io.Reader, start time.Time) ([]Session, error) {
	sk := SessionKinds[kind]
	if sk == "" {
		return nil, fmt.Errorf("%s: not a session file", kind)
	}
	if kind == "currentop" {
		pages, err := CurrentOps(r)
		if err != nil {
			return nil, err
		}
		var out []Session
		for i, p := range pages {
			ts := p.TS
			if ts.IsZero() {
				ts = start.Add(time.Duration(i) * time.Second)
			}
			for _, op := range p.Ops {
				s := Session{TS: ts, Kind: sk, SID: op.Opid, User: op.User, Client: op.Client, DB: op.NS, Command: op.Op,
					State: op.Desc, TimeSec: op.Secs, Waiting: op.WaitingForLock, Plan: op.PlanSummary, Query: cut(op.Command, MaxSessionQuery),
					Attrs: map[string]string{"type": op.Type, "num_yields": strconv.FormatInt(op.NumYields, 10)}}
				if op.Active {
					s.Attrs["active"] = "1"
				}
				if op.Background {
					s.Attrs["background"] = "1"
				}
				out = append(out, s)
			}
		}
		return out, nil
	}
	pages, err := SplitPages(r)
	if err != nil {
		return nil, err
	}
	var out []Session
	for i, p := range pages {
		ts := p.TS
		if ts.IsZero() {
			ts = start.Add(time.Duration(i) * time.Second)
		}
		for _, row := range Vertical(p.Lines) {
			out = append(out, sessionOf(sk, ts, row))
		}
	}
	return out, nil
}

func atof(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}

func nullable(s string) string {
	if s == "NULL" {
		return ""
	}
	return s
}

func sessionOf(kind string, ts time.Time, row Row) Session {
	s := Session{TS: ts, Kind: kind, Attrs: map[string]string{}}
	known := map[string]bool{}
	use := func(names ...string) {
		for _, n := range names {
			known[n] = true
		}
	}
	switch kind {
	case "processlist":
		s.SID, s.User, s.Client, s.DB = row.Get("Id"), row.Get("User"), row.Get("Host"), nullable(row.Get("db"))
		s.Command, s.State, s.TimeSec, s.Query = row.Get("Command"), nullable(row.Get("State")), atof(row.Get("Time")), nullable(row.Get("Info"))
		s.Waiting = strings.Contains(strings.ToLower(s.State), "lock")
		use("Id", "User", "Host", "db", "Command", "State", "Time", "Info")
	case "innodb_trx":
		s.SID, s.State, s.Query = row.Get("trx_mysql_thread_id"), row.Get("trx_state"), nullable(row.Get("trx_query"))
		s.Command = nullable(row.Get("trx_operation_state"))
		s.Waiting = s.State == "LOCK WAIT"
		use("trx_mysql_thread_id", "trx_state", "trx_query", "trx_operation_state") // trx_started (server local time) stays in attrs
	case "lock_wait":
		s.SID, s.TimeSec, s.Query = row.Get("waiting_thread"), atof(row.Get("wait_time")), nullable(row.Get("waiting_query"))
		s.Waiting, s.BlockingSID = true, row.Get("blocking_thread")
		s.DB, s.User, s.Client = nullable(row.Get("waiting_schema")), "", ""
		s.Command = "lock wait"
		s.State = strings.TrimSpace(nullable(row.Get("waiting_lock_type")) + " " + nullable(row.Get("waiting_lock_mode")))
		use("waiting_thread", "wait_time", "waiting_query", "blocking_thread", "waiting_schema", "waiting_lock_type", "waiting_lock_mode")
	case "pg_activity":
		s.SID, s.User, s.Client, s.DB = row.Get("pid"), nullable(row.Get("usename")), nullable(row.Get("client_addr")), nullable(row.Get("datname"))
		s.Command, s.State, s.TimeSec, s.Query = row.Get("backend_type"), nullable(row.Get("state")), atof(row.Get("query_sec")), nullable(row.Get("query"))
		s.Waiting = row.Get("wait_event_type") == "Lock"
		use("pid", "usename", "client_addr", "datname", "backend_type", "state", "query_sec", "query")
	case "pg_lock_wait":
		s.SID, s.TimeSec, s.Query = row.Get("waiting_pid"), atof(row.Get("wait_sec")), nullable(row.Get("waiting_query"))
		s.Waiting, s.BlockingSID = true, row.Get("blocking_pid")
		s.DB, s.User = nullable(row.Get("waiting_db")), nullable(row.Get("waiting_user"))
		s.Command = "lock wait"
		s.State = strings.TrimSpace(nullable(row.Get("wait_event_type")) + " " + nullable(row.Get("wait_event")))
		use("waiting_pid", "wait_sec", "waiting_query", "blocking_pid", "waiting_db", "waiting_user", "wait_event_type", "wait_event")
	}
	s.Query = cut(s.Query, MaxSessionQuery)
	for _, f := range row {
		if !known[f.Name] && f.Value != "" && f.Value != "NULL" {
			s.Attrs[f.Name] = cut(f.Value, 4<<10)
		}
	}
	return s
}

// StatusPoints reads mysqladmin (MySQL global status) or serverstatus (every numeric leaf,
// dotted). NaN values are left out.
func StatusPoints(kind string, r io.Reader, start time.Time) ([]Point, error) {
	var sr *Series
	var err error
	switch kind {
	case "mysqladmin", "pgstat": // pgstat is written as a status table like mysqladmin
		sr, err = Mysqladmin(r)
	case "serverstatus":
		sr, err = ServerStatusSeries(r)
	default:
		return nil, fmt.Errorf("%s: not a status file", kind)
	}
	if err != nil {
		return nil, err
	}
	fillTimes(sr.Times, start)
	var out []Point
	for _, n := range sr.Names {
		for i, v := range sr.Values[n] {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				out = append(out, Point{TS: sr.Times[i], Name: n, Value: v})
			}
		}
	}
	return out, nil
}

// OSMetrics reads the /proc files collected every second into named values, as collected
// (counters stay counters): procstat cpu.<field> (aggregate line, jiffies), ctxt, procs_running,
// procs_blocked; meminfo mem.<field> (bytes); procvmstat vm.<field>; diskstats
// disk.<dev>.<field>; netdev net.<if>.<field>; netsnmp snmp.<proto>.<field>; loadavg load.1,
// load.5, load.15, load.running, load.total.
func OSMetrics(kind string, r io.Reader, start time.Time) ([]Point, error) {
	if !OSKinds[kind] {
		return nil, fmt.Errorf("%s: not an OS file", kind)
	}
	pages, err := SplitPages(r)
	if err != nil {
		return nil, err
	}
	var out []Point
	for i, p := range pages {
		ts := p.TS
		if ts.IsZero() {
			ts = start.Add(time.Duration(i) * time.Second)
		}
		add := func(name string, v float64) {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				out = append(out, Point{TS: ts, Name: name, Value: v})
			}
		}
		switch kind {
		case "procstat":
			procStat(p.Lines, add)
		case "meminfo":
			memInfo(p.Lines, add)
		case "procvmstat":
			for _, l := range p.Lines {
				if f := strings.Fields(l); len(f) == 2 && vmWanted[f[0]] {
					add("vm."+f[0], atof(f[1]))
				}
			}
		case "diskstats":
			diskStats(p.Lines, add)
		case "netdev":
			netDev(p.Lines, add)
		case "netsnmp":
			netSNMP(p.Lines, add)
		case "loadavg":
			loadAvg(p.Lines, add)
		}
	}
	return out, nil
}

var cpuFields = []string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal", "guest", "guest_nice"}

func procStat(lines []string, add func(string, float64)) {
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "cpu":
			for i, name := range cpuFields {
				if i+1 < len(f) {
					add("cpu."+name, atof(f[i+1]))
				}
			}
		case "ctxt", "procs_running", "procs_blocked", "processes":
			add(f[0], atof(f[1]))
		}
	}
}

var memWanted = map[string]bool{"MemTotal": true, "MemFree": true, "MemAvailable": true, "Buffers": true, "Cached": true,
	"SwapTotal": true, "SwapFree": true, "Dirty": true, "Writeback": true, "AnonPages": true, "Shmem": true, "Slab": true,
	"AnonHugePages": true, "HugePages_Total": true, "HugePages_Free": true, "Committed_AS": true}

func memInfo(lines []string, add func(string, float64)) {
	for _, l := range lines {
		name, rest, ok := strings.Cut(l, ":")
		if !ok || !memWanted[name] {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v := atof(f[0])
		if len(f) > 1 && f[1] == "kB" {
			v *= 1024
		}
		add("mem."+strings.ToLower(name), v)
	}
}

var vmWanted = map[string]bool{"pswpin": true, "pswpout": true, "pgpgin": true, "pgpgout": true, "pgfault": true,
	"pgmajfault": true, "oom_kill": true, "allocstall": true, "pgscan_kswapd": true, "pgscan_direct": true,
	"pgsteal_kswapd": true, "pgsteal_direct": true, "thp_fault_alloc": true, "compact_stall": true}

// diskStats: /proc/diskstats fields after major, minor, name (kernel docs iostats.rst).
var diskFields = []string{"reads", "reads_merged", "sectors_read", "read_ms", "writes", "writes_merged", "sectors_written",
	"write_ms", "in_flight", "io_ms", "weighted_io_ms"}

func diskStats(lines []string, add func(string, float64)) {
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 14 || skipDisk(f[2]) {
			continue
		}
		for i, name := range diskFields {
			add("disk."+f[2]+"."+name, atof(f[3+i]))
		}
	}
}

// skipDisk leaves out devices that carry no I/O of their own: loop and ram disks.
func skipDisk(dev string) bool {
	return strings.HasPrefix(dev, "loop") || strings.HasPrefix(dev, "ram") || strings.HasPrefix(dev, "zram")
}

var netFields = []string{"rx_bytes", "rx_packets", "rx_errs", "rx_drop", "", "", "", "", "tx_bytes", "tx_packets", "tx_errs", "tx_drop"}

func netDev(lines []string, add func(string, float64)) {
	for _, l := range lines {
		name, rest, ok := strings.Cut(l, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" || strings.Contains(name, "|") || name == "lo" {
			continue
		}
		f := strings.Fields(rest)
		for i, n := range netFields {
			if n != "" && i < len(f) {
				add("net."+name+"."+n, atof(f[i]))
			}
		}
	}
}

// netSNMP reads /proc/net/snmp and netstat: header and value lines in pairs, "Tcp: a b c" then
// "Tcp: 1 2 3". Only a few fields are kept.
var snmpWanted = map[string]bool{"Tcp.ActiveOpens": true, "Tcp.PassiveOpens": true, "Tcp.AttemptFails": true,
	"Tcp.EstabResets": true, "Tcp.CurrEstab": true, "Tcp.RetransSegs": true, "Tcp.InErrs": true, "Tcp.OutRsts": true,
	"Udp.InErrors": true, "Udp.RcvbufErrors": true, "TcpExt.ListenOverflows": true, "TcpExt.ListenDrops": true,
	"TcpExt.TCPTimeouts": true, "TcpExt.TCPBacklogDrop": true}

func netSNMP(lines []string, add func(string, float64)) {
	head := map[string][]string{}
	for _, l := range lines {
		proto, rest, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		if _, err := strconv.ParseFloat(f[0], 64); err != nil {
			head[proto] = f
			continue
		}
		h := head[proto]
		for i, v := range f {
			if i < len(h) && snmpWanted[proto+"."+h[i]] {
				add("snmp."+strings.ToLower(proto)+"."+h[i], atof(v))
			}
		}
	}
}

func loadAvg(lines []string, add func(string, float64)) {
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		add("load.1", atof(f[0]))
		add("load.5", atof(f[1]))
		add("load.15", atof(f[2]))
		if run, tot, ok := strings.Cut(f[3], "/"); ok {
			add("load.running", atof(run))
			add("load.total", atof(tot))
		}
		return
	}
}

// BundleRows reads a bundle once into the rows of every table. Files that fail to parse are
// reported in errs and left out; the bundle itself was checked by ReadBundle's rules.
type BundleRows struct {
	Sessions []Session
	Status   []Point
	OS       []Point
	Errs     []string
}

// ReadRows reads every file of a bundle that maps to a table.
func ReadRows(data []byte, lim Limits, start time.Time) (BundleRows, error) {
	var out BundleRows
	err := ReadBundle(bytes.NewReader(data), lim, func(name string, _ int64, r io.Reader) error {
		_, kind, ok := SplitName(name)
		if !ok {
			return nil
		}
		var err error
		switch {
		case SessionKinds[kind] != "":
			var s []Session
			s, err = Sessions(kind, r, start)
			out.Sessions = append(out.Sessions, s...)
		case StatusKinds[kind]:
			var p []Point
			p, err = StatusPoints(kind, r, start)
			out.Status = append(out.Status, p...)
		case OSKinds[kind]:
			var p []Point
			p, err = OSMetrics(kind, r, start)
			out.OS = append(out.OS, p...)
		}
		if err != nil {
			out.Errs = append(out.Errs, kind+": "+err.Error())
		}
		return nil
	})
	return out, err
}
