package mysql

import (
	"bufio"
	"fmt"
	"os"
	"sort"
	"strings"
)

// optKey normalizes an option name the way mysqld does: dashes and underscores are the same.
func optKey(k string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(k)), "-", "_")
}

// cnfLine splits an option line of an option file into key and value. ok is false for blank
// lines, comments, section headers and !include directives.
func cnfLine(line string) (key, val string, ok bool) {
	t := strings.TrimSpace(line)
	if t == "" || t[0] == '#' || t[0] == ';' || t[0] == '[' || t[0] == '!' {
		return "", "", false
	}
	k, v, hasValue := strings.Cut(t, "=")
	if !hasValue { // bare option, maybe with a trailing comment: "disable_log_bin   #기본:켜짐"
		if i := strings.Index(k, "#"); i >= 0 {
			k = k[:i]
		}
	}
	v = strings.TrimSpace(v)
	// trailing comment: rpmbuilder's my.cnf annotates every line ("= 3306  #기본:3306")
	if i := strings.Index(v, "#"); i >= 0 && !strings.HasPrefix(v, "\"") {
		v = strings.TrimSpace(v[:i])
	}
	return optKey(k), strings.Trim(v, `"'`), true
}

func section(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
		return strings.ToLower(strings.TrimSpace(t[1 : len(t)-1])), true
	}
	return "", false
}

// ServerOptions returns the [mysqld] options of an option file (the last value wins, like mysqld).
func ServerOptions(content string) map[string]string {
	opts := map[string]string{}
	in := false
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		if s, ok := section(sc.Text()); ok {
			in = s == "mysqld"
			continue
		}
		if k, v, ok := cnfLine(sc.Text()); ok && in {
			opts[k] = v
		}
	}
	return opts
}

// EditServer sets and removes [mysqld] options, keeping comments and the order of the file.
// A set option replaces the existing line (the last one if repeated) or is added at the end of
// the section; an empty value writes the bare option name (e.g. skip_name_resolve). A removed
// option is commented out, so the change stays visible to whoever reads the file.
func EditServer(content string, set map[string]string, remove []string, note string) (string, error) {
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	start, end := -1, len(lines) // [mysqld] header line, first line after the section
	for i, l := range lines {
		if s, ok := section(l); ok {
			if start >= 0 && end == len(lines) {
				end = i
			}
			if s == "mysqld" {
				if start >= 0 {
					return "", fmt.Errorf("my.cnf has more than one [mysqld] section")
				}
				start, end = i, len(lines)
			}
		}
	}
	if start < 0 {
		return "", fmt.Errorf("my.cnf has no [mysqld] section")
	}
	rm := map[string]bool{}
	for _, k := range remove {
		rm[optKey(k)] = true
	}
	want := map[string]string{}
	for k, v := range set {
		k = optKey(k)
		if k == "" || strings.ContainsAny(k, " \t=#[]") || strings.ContainsAny(v, "\n\r#") {
			return "", fmt.Errorf("invalid option %q = %q", k, v)
		}
		want[k] = v
	}
	render := func(k, v string) string {
		l := k
		if v != "" {
			l = fmt.Sprintf("%-39s = %s", k, v)
		}
		if note != "" {
			l += "  # " + note
		}
		return l
	}
	last := map[string]int{}
	for i := start + 1; i < end; i++ {
		if k, _, ok := cnfLine(lines[i]); ok {
			last[k] = i
		}
	}
	for i := start + 1; i < end; i++ {
		k, _, ok := cnfLine(lines[i])
		if !ok {
			continue
		}
		switch {
		case rm[k]:
			lines[i] = "#" + lines[i]
			if note != "" {
				lines[i] += "  # " + note
			}
		case last[k] == i:
			if v, ok := want[k]; ok {
				lines[i] = render(k, v)
				delete(want, k)
			}
		}
	}
	add := make([]string, 0, len(want))
	for k := range want {
		add = append(add, k)
	}
	sort.Strings(add)
	ins := end
	for ins > start+1 && strings.TrimSpace(lines[ins-1]) == "" {
		ins--
	}
	extra := make([]string, 0, len(add))
	for _, k := range add {
		extra = append(extra, render(k, want[k]))
	}
	out := append(append(append([]string{}, lines[:ins]...), extra...), lines[ins:]...)
	return strings.Join(out, "\n") + "\n", nil
}

// readServerOptions reads the [mysqld] options of the file at path.
func readServerOptions(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ServerOptions(string(b)), nil
}

// binlogOn reports whether options leave the binary log on (MySQL 8+: on unless disabled).
func binlogOn(opts map[string]string) bool {
	if _, off := opts["disable_log_bin"]; off {
		return false
	}
	if _, off := opts["skip_log_bin"]; off {
		return false
	}
	if v, ok := opts["log_bin"]; ok && (v == "0" || strings.EqualFold(v, "off")) {
		return false
	}
	return true
}
