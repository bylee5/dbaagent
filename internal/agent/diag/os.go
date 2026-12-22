package diag

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// OS collects the server files of a capture from /proc (docs/diag.md 5.3, E1): no netstat,
// iostat or lsof, which AL2023 servers lack.
type OS struct {
	Proc string                                                                 // "/proc"; tests use a directory
	Look func(name string) (string, error)                                      // exec.LookPath
	Run  func(ctx context.Context, name string, args ...string) ([]byte, error) // runs a command
}

// procFiles are copied every second under pt-stalk's names.
var procFiles = []struct{ kind, path string }{
	{"diskstats", "diskstats"}, {"procstat", "stat"}, {"procvmstat", "vmstat"}, {"meminfo", "meminfo"},
	{"interrupts", "interrupts"}, {"loadavg", "loadavg"}, {"netdev", "net/dev"},
}

func (o OS) proc() string {
	if o.Proc == "" {
		return "/proc"
	}
	return o.Proc
}

func (o OS) look(name string) (string, bool) {
	look := o.Look
	if look == nil {
		look = exec.LookPath
	}
	p, err := look(name)
	return p, err == nil
}

func (o OS) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if o.Run != nil {
		return o.Run(ctx, name, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

// Tick copies the /proc files and the file system usage.
func (o OS) Tick(w *Writer, at time.Time) {
	for _, f := range procFiles {
		b, err := os.ReadFile(filepath.Join(o.proc(), f.path))
		if err != nil {
			if !os.IsNotExist(err) {
				w.Fail(f.kind, err)
			}
			continue
		}
		w.Page(f.kind, at, b)
	}
	var snmp []byte
	for _, p := range []string{"net/snmp", "net/netstat"} {
		if b, err := os.ReadFile(filepath.Join(o.proc(), p)); err == nil {
			snmp = append(snmp, b...)
		}
	}
	if len(snmp) > 0 {
		w.Page("netsnmp", at, snmp)
	}
	if df := o.df(); len(df) > 0 {
		w.Page("df", at, df)
	}
}

// Start writes the process list and, when installed, top; with the options, the open files and
// memory map of the engine's process. It starts vmstat for the capture, if installed; the
// returned function waits for it.
func (o OS) Start(ctx context.Context, w *Writer, at time.Time, process string, lsof, pmap bool, seconds int) func() {
	w.Page("ps", at, o.ps())
	if top, ok := o.look("top"); ok {
		if b, err := o.run(ctx, top, "-bn1"); err == nil {
			w.Page("top", at, b)
		} else {
			w.Fail("top", err)
		}
	}
	pid := o.pid(process)
	if lsof && pid > 0 {
		w.Page("lsof", at, o.fds(pid))
	}
	if pmapCmd, ok := o.look("pmap"); pmap && pid > 0 && ok {
		if b, err := o.run(ctx, pmapCmd, "-x", strconv.Itoa(pid)); err == nil {
			w.Append("pmap", b)
		} else {
			w.Fail("pmap", err)
		}
	}
	vm, ok := o.look("vmstat")
	if !ok || seconds < 1 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, cancel := context.WithTimeout(ctx, time.Duration(seconds+30)*time.Second)
		defer cancel()
		var b []byte
		var err error
		if o.Run != nil {
			b, err = o.Run(c, vm, "1", strconv.Itoa(seconds))
		} else {
			b, err = exec.CommandContext(c, vm, "1", strconv.Itoa(seconds)).Output()
		}
		if len(b) > 0 {
			w.Append("vmstat", b)
		}
		if err != nil && c.Err() == nil {
			w.Fail("vmstat", err)
		}
	}()
	return func() { <-done }
}

// pid finds the process by its command name (/proc/<pid>/comm), the lowest pid first.
func (o OS) pid(name string) int {
	if name == "" {
		return 0
	}
	ents, _ := os.ReadDir(o.proc())
	best := 0
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(o.proc(), e.Name(), "comm"))
		if err == nil && strings.TrimSpace(string(b)) == name && (best == 0 || n < best) {
			best = n
		}
	}
	return best
}

// fds lists a process's open files like "ls -l /proc/<pid>/fd", which pt-stalk fell back to.
func (o OS) fds(pid int) []byte {
	dir := filepath.Join(o.proc(), strconv.Itoa(pid), "fd")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return []byte(err.Error() + "\n")
	}
	sort.Slice(ents, func(i, j int) bool {
		a, _ := strconv.Atoi(ents[i].Name())
		b, _ := strconv.Atoi(ents[j].Name())
		return a < b
	})
	var b bytes.Buffer
	fmt.Fprintf(&b, "total %d\n", len(ents))
	for _, e := range ents {
		t, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "fd %s -> %s\n", e.Name(), t)
	}
	return b.Bytes()
}

// ps lists processes from /proc/<pid>/stat and cmdline.
func (o OS) ps() []byte {
	ents, _ := os.ReadDir(o.proc())
	type proc struct {
		pid, ppid int
		state     string
		rssKB     int64
		cpu       float64
		cmd       string
	}
	var ps []proc
	page := int64(os.Getpagesize())
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := os.ReadFile(filepath.Join(o.proc(), e.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ... utime(14) stime(15) ... rss(24)
		s := string(st)
		end := strings.LastIndexByte(s, ')')
		if end < 0 {
			continue
		}
		comm := s[strings.IndexByte(s, '(')+1 : end]
		f := strings.Fields(s[end+1:])
		if len(f) < 22 {
			continue
		}
		p := proc{pid: pid, state: f[0], cmd: "[" + comm + "]"}
		p.ppid, _ = strconv.Atoi(f[1])
		ut, _ := strconv.ParseFloat(f[11], 64)
		stt, _ := strconv.ParseFloat(f[12], 64)
		p.cpu = (ut + stt) / 100 // USER_HZ
		rss, _ := strconv.ParseInt(f[21], 10, 64)
		p.rssKB = rss * page / 1024
		if cl, err := os.ReadFile(filepath.Join(o.proc(), e.Name(), "cmdline")); err == nil && len(cl) > 0 {
			c := strings.TrimSpace(strings.ReplaceAll(string(cl), "\x00", " "))
			if len(c) > 512 {
				c = c[:512]
			}
			p.cmd = c
		}
		ps = append(ps, p)
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].pid < ps[j].pid })
	var b bytes.Buffer
	fmt.Fprintf(&b, "%7s %7s %1s %10s %10s %s\n", "PID", "PPID", "S", "RSS_KB", "CPU_SEC", "CMD")
	for _, p := range ps {
		fmt.Fprintf(&b, "%7d %7d %1s %10d %10.1f %s\n", p.pid, p.ppid, p.state, p.rssKB, p.cpu, p.cmd)
	}
	return b.Bytes()
}

// pseudoFS are mounts df -h leaves out or nobody needs in a capture.
var pseudoFS = map[string]bool{"proc": true, "sysfs": true, "devpts": true, "cgroup": true, "cgroup2": true,
	"securityfs": true, "pstore": true, "bpf": true, "tracefs": true, "debugfs": true, "mqueue": true,
	"hugetlbfs": true, "configfs": true, "fusectl": true, "autofs": true, "binfmt_misc": true, "nsfs": true,
	"rpc_pipefs": true, "selinuxfs": true, "efivarfs": true, "devtmpfs": true, "ramfs": true}

// df writes the file systems in /proc/mounts like "df -h".
func (o OS) df() []byte {
	f, err := os.Open(filepath.Join(o.proc(), "mounts"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var b bytes.Buffer
	fmt.Fprintf(&b, "%-30s %6s %6s %6s %4s %s\n", "Filesystem", "Size", "Used", "Avail", "Use%", "Mounted on")
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := strings.Fields(sc.Text())
		if len(m) < 3 || pseudoFS[m[2]] || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		size, free, avail, err := statfs(m[1])
		if err != nil || size == 0 {
			continue
		}
		used := size - free
		pct := 0.0
		if used+avail > 0 {
			pct = float64(used) * 100 / float64(used+avail)
		}
		fmt.Fprintf(&b, "%-30s %6s %6s %6s %3.0f%% %s\n", m[0], human(size), human(used), human(avail), pct, m[1])
	}
	return b.Bytes()
}

func human(n uint64) string {
	f := float64(n)
	for _, u := range []string{"B", "K", "M", "G", "T"} {
		if f < 1024 {
			if u == "B" {
				return fmt.Sprintf("%.0f%s", f, u)
			}
			return fmt.Sprintf("%.1f%s", f, u)
		}
		f /= 1024
	}
	return fmt.Sprintf("%.1fP", f)
}

// CPU computes the busy percent of all CPUs between two calls from /proc/stat.
type CPU struct {
	Proc        string
	busy, total uint64
	ok          bool
}

// Percent returns the busy percent since the last call; the first call has no value.
func (c *CPU) Percent() (float64, bool) {
	proc := c.Proc
	if proc == "" {
		proc = "/proc"
	}
	b, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return 0, false
	}
	line, _, _ := strings.Cut(string(b), "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return 0, false
	}
	var total, idle uint64
	for i, s := range f[1:] {
		v, _ := strconv.ParseUint(s, 10, 64)
		if i >= 8 { // guest and guest_nice are already in user and nice
			break
		}
		total += v
		if i == 3 || i == 4 { // idle, iowait
			idle += v
		}
	}
	busy := total - idle
	prevBusy, prevTotal, had := c.busy, c.total, c.ok
	c.busy, c.total, c.ok = busy, total, true
	if !had || total <= prevTotal || busy < prevBusy {
		return 0, false
	}
	return float64(busy-prevBusy) * 100 / float64(total-prevTotal), true
}
