package diag

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// historyKeep is how many checks the trigger file shows.
const historyKeep = 30

// Checker decides when the triggers fire (docs/diag.md 4.2): a trigger fires after Cycles
// checks in a row past its value. A delta trigger compares the change per second since the
// previous check; the first check and a drop (restart) do not count.
type Checker struct {
	counts map[string]int
	prev   map[string]sample
	hist   []check
}

type sample struct {
	v  float64
	at time.Time
}

type check struct {
	at     time.Time
	values map[string]float64
}

// NewChecker returns a checker with no history.
func NewChecker() *Checker { return &Checker{counts: map[string]int{}, prev: map[string]sample{}} }

// Reset forgets the counts and the previous values (after a capture, a lost connection or a
// policy change).
func (c *Checker) Reset() {
	c.counts = map[string]int{}
	c.prev = map[string]sample{}
}

// Observe takes the raw values of one check, by trigger name (missing: no value). It returns
// the trigger that fired, "" if none, and the compared values of this check.
func (c *Checker) Observe(at time.Time, triggers []api.DiagTrigger, raw map[string]float64) (string, map[string]float64) {
	vals := map[string]float64{}
	fired := ""
	for _, t := range triggers {
		v, ok := raw[t.Name]
		if ok && t.Delta {
			p, had := c.prev[t.Name]
			c.prev[t.Name] = sample{v, at}
			dt := at.Sub(p.at).Seconds()
			if !had || dt <= 0 || v < p.v {
				ok = false
			} else {
				v = (v - p.v) / dt
			}
		}
		if ok && (math.IsNaN(v) || math.IsInf(v, 0)) {
			ok = false
		}
		past := false
		if ok {
			vals[t.Name] = v
			past = t.Op == ">" && v > t.Value || t.Op == "<" && v < t.Value
		}
		if past {
			c.counts[t.Name]++
		} else {
			c.counts[t.Name] = 0
		}
		if fired == "" && c.counts[t.Name] >= t.Cycles {
			fired = t.Name
		}
	}
	c.hist = append(c.hist, check{at, vals})
	if len(c.hist) > historyKeep {
		c.hist = c.hist[len(c.hist)-historyKeep:]
	}
	if fired != "" {
		c.counts = map[string]int{}
	}
	return fired, vals
}

// History is the trigger file (<prefix>-trigger-<name>): the trigger, the policy's triggers
// and the last checks.
func (c *Checker) History(fired string, triggers []api.DiagTrigger, loc *time.Location) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "trigger: %s\n", fired)
	for _, t := range triggers {
		fmt.Fprintf(&b, "condition: %s\n", Describe(t))
	}
	var names []string
	for _, t := range triggers {
		names = append(names, t.Name)
	}
	fmt.Fprintf(&b, "\n%-19s  %s\n", "time", strings.Join(names, "  "))
	for _, h := range c.hist {
		var row []string
		for _, n := range names {
			if v, ok := h.values[n]; ok {
				row = append(row, fmt.Sprintf("%s=%s", n, num(v)))
			} else {
				row = append(row, n+"=-")
			}
		}
		fmt.Fprintf(&b, "%s  %s\n", h.at.In(loc).Format("2006-01-02 15:04:05"), strings.Join(row, "  "))
	}
	return []byte(b.String())
}

// Describe writes a trigger as text: "threads_running: status Threads_running > 150 (5 in a row)".
func Describe(t api.DiagTrigger) string {
	src := t.Source
	if t.Var != "" {
		src += " " + t.Var
	}
	if t.Delta {
		src += "/s"
	}
	return fmt.Sprintf("%s: %s %s %s (%d in a row)", t.Name, src, t.Op, num(t.Value), t.Cycles)
}

func num(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}
