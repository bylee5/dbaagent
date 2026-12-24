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
