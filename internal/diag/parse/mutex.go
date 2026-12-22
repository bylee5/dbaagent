package parse

import (
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
)

// MutexDelta is the change of one InnoDB mutex or rwlock between the start and end of a capture.
type MutexDelta struct {
	Name  string `json:"name"`
	Start int64  `json:"start"`
	End   int64  `json:"end"`
	Delta int64  `json:"delta"`
}

// MutexDeltas compares SHOW ENGINE INNODB MUTEX taken at the start and end (RainGauge
// get_mutex_deltas). Rows are matched by name, not by position, and the same name is summed.
// The result is sorted by delta, largest first, then by name.
func MutexDeltas(start, end io.Reader) ([]MutexDelta, error) {
	a, err := mutexWaits(start)
	if err != nil {
		return nil, err
	}
	b, err := mutexWaits(end)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for n := range a {
		names[n] = true
	}
	for n := range b {
		names[n] = true
	}
	out := make([]MutexDelta, 0, len(names))
	for n := range names {
		out = append(out, MutexDelta{Name: n, Start: a[n], End: b[n], Delta: b[n] - a[n]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Delta != out[j].Delta {
			return out[i].Delta > out[j].Delta
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// mutexWaits reads "Type\tName\tStatus" rows with a "waits=N" status.
func mutexWaits(r io.Reader) (map[string]int64, error) {
	m := map[string]int64{}
	err := eachLine(r, func(line string) {
		f := strings.Split(line, "\t")
		if len(f) < 3 || f[0] == "Type" {
			return
		}
		_, v, ok := strings.Cut(f[2], "=")
		if !ok {
			return
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return
		}
		m[f[1]] += n
	})
	return m, err
}

// Count is a value and how often it appeared.
type Count struct {
	Key string `json:"key"`
	N   int    `json:"n"`
}

// LsofSummary counts a process's open files.
type LsofSummary struct {
	Total   int     `json:"total"`
	Deleted int     `json:"deleted"` // files already removed but still open
	ByType  []Count `json:"by_type"` // file, socket, pipe, anon_inode, device, other
	ByDir   []Count `json:"by_dir"`  // directory of regular files
}

// Lsof summarizes the lsof file (RainGauge counted columns 1 and 5). It reads both forms
// pt-stalk writes: real lsof output (a COMMAND header), and its fallback "ls -l /proc/<pid>/fd"
// ("... 12 -> /data/mysql/tmp/#992002 (deleted)").
func Lsof(r io.Reader) (LsofSummary, error) {
	var s LsofSummary
	types, dirs := map[string]int{}, map[string]int{}
	lsofForm := false
	typeCol, nameCol := -1, -1
	err := eachLine(r, func(line string) {
		f := strings.Fields(line)
		if len(f) == 0 {
			return
		}
		if f[0] == "COMMAND" {
			lsofForm = true
			for i, h := range f {
				switch h {
				case "TYPE":
					typeCol = i
				case "NAME":
					nameCol = i
				}
			}
			return
		}
		var target, kind string
		if lsofForm {
			if typeCol < 0 || nameCol < 0 || len(f) <= nameCol {
				return
			}
			target = strings.Join(f[nameCol:], " ")
			switch t := f[typeCol]; t {
			case "REG", "DIR":
				kind = "file"
			case "IPv4", "IPv6", "unix", "sock":
				kind = "socket"
			case "FIFO":
				kind = "pipe"
			case "CHR", "BLK":
				kind = "device"
			default:
				kind = strings.ToLower(t)
			}
		} else {
			_, t, ok := strings.Cut(line, " -> ")
			if !ok {
				return
			}
			target = t
			kind = fdKind(t)
		}
		s.Total++
		types[kind]++
		if strings.HasSuffix(target, " (deleted)") {
			s.Deleted++
			target = strings.TrimSuffix(target, " (deleted)")
		}
		if kind == "file" && strings.HasPrefix(target, "/") {
			dirs[path.Dir(target)]++
		}
	})
	s.ByType, s.ByDir = counts(types), counts(dirs)
	return s, err
}

func fdKind(t string) string {
	switch {
	case strings.HasPrefix(t, "socket:"):
		return "socket"
	case strings.HasPrefix(t, "pipe:"):
		return "pipe"
	case strings.HasPrefix(t, "anon_inode:"):
		return "anon_inode"
	case strings.HasPrefix(t, "/dev/"):
		return "device"
	case strings.HasPrefix(t, "/"):
		return "file"
	}
	return "other"
}

// counts sorts by count, largest first, then by key.
func counts(m map[string]int) []Count {
	out := make([]Count, 0, len(m))
	for k, n := range m {
		out = append(out, Count{k, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].N != out[j].N {
			return out[i].N > out[j].N
		}
		return out[i].Key < out[j].Key
	})
	return out
}
