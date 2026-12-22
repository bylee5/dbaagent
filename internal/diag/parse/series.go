package parse

import (
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Series is a set of numeric time series sampled together: MySQL global status or MongoDB
// serverStatus. Every slice in Values has len(Times) entries; NaN marks a missing or
// non-numeric value.
type Series struct {
	Times  []time.Time // zero when the file carried no time (mysqladmin output)
	Names  []string    // in first-seen order
	Values map[string][]float64
}

func newSeries() *Series { return &Series{Values: map[string][]float64{}} }

// add starts a new sample.
func (s *Series) add(t time.Time) {
	s.Times = append(s.Times, t)
	for _, n := range s.Names {
		s.Values[n] = append(s.Values[n], math.NaN())
	}
}

func (s *Series) set(name string, v float64) {
	vals, ok := s.Values[name]
	if !ok {
		s.Names = append(s.Names, name)
		vals = make([]float64, len(s.Times))
		for i := range vals {
			vals[i] = math.NaN()
		}
	}
	vals[len(vals)-1] = v
	s.Values[name] = vals
}

// Get returns a series, or nil.
func (s *Series) Get(name string) []float64 { return s.Values[name] }

// Delta returns the change between samples of a counter: entry 0 is NaN, and so is a drop
// (server restart) or a gap.
func Delta(vals []float64) []float64 {
	out := make([]float64, len(vals))
	for i := range vals {
		out[i] = math.NaN()
		if i == 0 {
			continue
		}
		d := vals[i] - vals[i-1]
		if !math.IsNaN(d) && d >= 0 {
			out[i] = d
		}
	}
	return out
}

var statusName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Mysqladmin reads "mysqladmin ext -i1" output (RainGauge parse_mysqladmin): one table per
// second, each starting with a "| Variable_name | Value |" header. A row must start with "| "
// and end with "|"; the lines of a multi-line value (Rsa_public_key) are skipped. TS lines, if
// any, give the time of the next table. A repeated name without a header also starts a sample.
func Mysqladmin(r io.Reader) (*Series, error) {
	s := newSeries()
	var pending time.Time
	seen := map[string]bool{}
	open := false
	start := func() {
		s.add(pending)
		pending = time.Time{}
		seen = map[string]bool{}
		open = true
	}
	err := eachLine(r, func(line string) {
		if ts, ok := ParseTS(line); ok {
			pending = ts
			return
		}
		line = strings.TrimRight(line, " \t")
		if len(line) < 3 || line[0] != '|' || line[len(line)-1] != '|' {
			return
		}
		name, value, ok := strings.Cut(line[1:len(line)-1], "|")
		if !ok {
			return
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if name == "Variable_name" {
			start()
			return
		}
		if !statusName.MatchString(name) {
			return
		}
		if !open || seen[name] {
			start()
		}
		seen[name] = true
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			v = math.NaN()
		}
		s.set(name, v)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Preset is a named group of series drawn on one graph (RainGauge status_presets). An entry
// "a|b" names alternatives across server versions: the first one present is drawn.
type Preset struct {
	Name string   `json:"name"`
	Vars []string `json:"vars"`
}

// Resolve returns the series to draw: for each entry the first alternative has reports
// present. Entries with none present are returned in missing.
func (p Preset) Resolve(has func(string) bool) (vars, missing []string) {
	for _, v := range p.Vars {
		found := ""
		for _, alt := range strings.Split(v, "|") {
			if has(alt) {
				found = alt
				break
			}
		}
		if found == "" {
			missing = append(missing, v)
			continue
		}
		vars = append(vars, found)
	}
	return vars, missing
}

// MySQLPresets are RainGauge's status_presets with the variables MySQL 8.4 and later still have
// (docs/diag.md 9.3).
var MySQLPresets = []Preset{
	{"Bandwidth", []string{"Bytes_sent", "Bytes_received"}},
	{"Threads", []string{"Threads_connected", "Threads_running"}},
	{"DML", []string{"Questions", "Com_select", "Com_insert", "Com_update", "Com_delete", "Com_replace"}},
	{"Select_Types", []string{"Select_full_join", "Select_full_range_join", "Select_range", "Select_range_check", "Select_scan"}},
	{"Row_Lock", []string{"Innodb_row_lock_current_waits", "Innodb_row_lock_waits", "Innodb_row_lock_time"}},
	{"LSN", []string{"Innodb_redo_log_current_lsn", "Innodb_redo_log_flushed_to_disk_lsn", "Innodb_redo_log_checkpoint_lsn"}},
	{"Log", []string{"Innodb_log_writes", "Innodb_log_write_requests", "Innodb_log_waits"}},
	{"Pages", []string{"Innodb_pages_created", "Innodb_pages_read", "Innodb_pages_written"}},
	{"Rows", []string{"Innodb_rows_read", "Innodb_rows_updated", "Innodb_rows_inserted", "Innodb_rows_deleted"}},
	{"Pending", []string{"Innodb_data_pending_fsyncs", "Innodb_data_pending_writes", "Innodb_data_pending_reads"}},
	{"Binlog", []string{"Binlog_cache_use", "Binlog_cache_disk_use"}},
}

// mysqlGauges are the status variables drawn as they are, not as a change per second
// (RainGauge non_delta_status_vars and the gauges this design added).
var mysqlGauges = map[string]bool{
	"Threads_running": true, "Threads_connected": true,
	"Innodb_data_pending_fsyncs": true, "Innodb_data_pending_writes": true, "Innodb_data_pending_reads": true,
	"Innodb_os_log_pending_fsyncs": true, "Innodb_os_log_pending_writes": true,
	"Innodb_row_lock_current_waits": true,
	"Innodb_redo_log_current_lsn":   true, "Innodb_redo_log_flushed_to_disk_lsn": true, "Innodb_redo_log_checkpoint_lsn": true,
}

// MySQLGauge reports whether a status variable is drawn as it is rather than as a change.
func MySQLGauge(name string) bool { return mysqlGauges[name] }
