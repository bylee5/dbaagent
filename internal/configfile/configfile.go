// Package configfile reads the engines' server configuration files for the config history
// (DESIGN 8.2): it hides secrets before a copy leaves the host and compares two copies option by
// option. The agent and the controller share it so both see the same options.
package configfile

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"gopkg.in/yaml.v3"
)

// Engines and the one file watched for each.
const (
	MySQL   = "mysql"
	MongoDB = "mongodb"
)

// Name is the file name used in the bucket (config/<name>/).
func Name(engine string) string {
	switch engine {
	case MySQL:
		return "my.cnf"
	case MongoDB:
		return "mongod.conf"
	}
	return ""
}

// Masked replaces a secret value.
const Masked = "***"

// SHA256 is the hex sha256 of a (masked) copy.
func SHA256(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

func secretKey(k string) bool { return strings.Contains(strings.ToLower(k), "password") }

// Redact hides the value of every option whose name contains "password" (any case): in my.cnf
// in every section, in mongod.conf the last element of the dotted path. The rest of the file is
// kept as it is, comments included.
func Redact(engine, content string) string {
	switch engine {
	case MySQL:
		return redactCnf(content)
	case MongoDB:
		return redactYAML(content)
	}
	return content
}

func redactCnf(content string) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(content, "\n") {
		body := strings.TrimRight(line, "\r\n")
		if k, _, ok := CnfLine(body); ok && secretKey(k) {
			if i := strings.Index(body, "="); i >= 0 {
				out.WriteString(body[:i+1] + " " + Masked + line[len(body):])
				continue
			}
		}
		out.WriteString(line)
	}
	return out.String()
}

// yamlSecretRE matches a block-style "key: value" line whose key holds "password".
var yamlSecretRE = regexp.MustCompile(`(?i)^(\s*(?:-\s+)?["']?[A-Za-z0-9_.-]*password[A-Za-z0-9_.-]*["']?\s*:)(\s*)(\S.*)$`)

func redactYAML(content string) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(content, "\n") {
		body := strings.TrimRight(line, "\r\n")
		if m := yamlSecretRE.FindStringSubmatch(body); m != nil && !strings.HasPrefix(strings.TrimSpace(m[3]), "#") {
			out.WriteString(m[1] + ` "` + Masked + `"` + line[len(body):]) // quoted: a bare * starts an alias
			continue
		}
		out.WriteString(line)
	}
	s := out.String()
	// flow style ({bind: {queryPassword: x}}) or a value on the next line: the lines above do
	// not see it, so mask the parsed document instead (formatting is lost, the secret too)
	var doc yaml.Node
	if yaml.Unmarshal([]byte(s), &doc) != nil {
		return s // not YAML: mongod refuses it anyway; nothing parseable can be masked better
	}
	if !maskNode(&doc, false) {
		return s
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if enc.Encode(&doc) != nil {
		return s
	}
	return b.String()
}

// maskNode masks the unmasked secret scalars under n and reports whether it changed any.
func maskNode(n *yaml.Node, secret bool) bool {
	changed := false
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			changed = maskNode(c, secret) || changed
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			changed = maskNode(n.Content[i+1], secret || secretKey(n.Content[i].Value)) || changed
		}
	case yaml.ScalarNode:
		if secret && n.Value != Masked {
			n.Value, n.Style, n.Tag = Masked, 0, "!!str"
			return true
		}
	case yaml.AliasNode:
		if secret {
			n.Kind, n.Value, n.Alias, n.Tag = yaml.ScalarNode, Masked, nil, "!!str"
			return true
		}
	}
	return changed
}

// OptKey normalizes a my.cnf option name the way mysqld does: dashes and underscores are the same.
func OptKey(k string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(k)), "-", "_")
}

// CnfLine splits an option line of a MySQL option file into key and value. ok is false for
// blank lines, comments, section headers and !include directives.
func CnfLine(line string) (key, val string, ok bool) {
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
	return OptKey(k), strings.Trim(v, `"'`), true
}

// CnfSection returns the lower-case name of a [section] line.
func CnfSection(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
		return strings.ToLower(strings.TrimSpace(t[1 : len(t)-1])), true
	}
	return "", false
}

// Options flattens a copy into comparable options: my.cnf "[section] key" (the last value wins,
// like mysqld), mongod.conf the dotted path ("net.port"; lists as one JSON-like value).
func Options(engine, content string) (map[string]string, error) {
	switch engine {
	case MySQL:
		opts := map[string]string{}
		sec := ""
		sc := bufio.NewScanner(strings.NewReader(content))
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if s, ok := CnfSection(sc.Text()); ok {
				sec = s
				continue
			}
			if k, v, ok := CnfLine(sc.Text()); ok {
				opts["["+sec+"] "+k] = v
			}
		}
		return opts, sc.Err()
	case MongoDB:
		var m any
		if err := yaml.Unmarshal([]byte(content), &m); err != nil {
			return nil, fmt.Errorf("mongod.conf: %w", err)
		}
		opts := map[string]string{}
		flatten("", m, opts)
		return opts, nil
	}
	return nil, fmt.Errorf("unknown engine %q", engine)
}

func flatten(prefix string, v any, out map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, c, out)
		}
	case nil:
		if prefix != "" {
			out[prefix] = ""
		}
	default:
		if prefix != "" {
			out[prefix] = scalar(t)
		}
	}
}

func scalar(v any) string {
	switch t := v.(type) {
	case []any:
		parts := make([]string, len(t))
		for i, c := range t {
			parts[i] = scalar(c)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ": " + scalar(t[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// Change is one option that differs between two copies.
type Change = api.ConfigOption

// Diff compares two option sets, sorted by key.
func Diff(old, new map[string]string) []Change {
	var out []Change
	for k, nv := range new {
		ov, ok := old[k]
		switch {
		case !ok:
			out = append(out, Change{Key: k, New: nv, Kind: "added"})
		case ov != nv:
			out = append(out, Change{Key: k, Old: ov, New: nv, Kind: "changed"})
		}
	}
	for k, ov := range old {
		if _, ok := new[k]; !ok {
			out = append(out, Change{Key: k, Old: ov, Kind: "removed"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Summary is a one-line description of a diff ("3 options: + a, - b, ~ c=1→2"), at most max
// options listed.
func Summary(ch []Change, max int) string {
	if len(ch) == 0 {
		return "no option changed (comments or layout only)"
	}
	parts := make([]string, 0, min(len(ch), max))
	for i, c := range ch {
		if i == max {
			parts = append(parts, fmt.Sprintf("… %d more", len(ch)-max))
			break
		}
		switch c.Kind {
		case "added":
			parts = append(parts, "+ "+c.Key+"="+c.New)
		case "removed":
			parts = append(parts, "- "+c.Key)
		default:
			parts = append(parts, "~ "+c.Key+"="+c.Old+"→"+c.New)
		}
	}
	n := "options"
	if len(ch) == 1 {
		n = "option"
	}
	return fmt.Sprintf("%d %s: %s", len(ch), n, strings.Join(parts, ", "))
}

// Unified is a line diff of two copies in unified format with 3 lines of context.
func Unified(a, b, nameA, nameB string) string {
	al, bl := lines(a), lines(b)
	// longest common subsequence table; config files are small
	n, m := len(al), len(bl)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type op struct {
		kind byte // ' ', '-', '+'
		text string
		ai   int // line numbers (0-based) in a and b before this op
		bi   int
	}
	var ops []op
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && al[i] == bl[j]:
			ops = append(ops, op{' ', al[i], i, j})
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]): // removals before additions
			ops = append(ops, op{'-', al[i], i, j})
			i++
		default:
			ops = append(ops, op{'+', bl[j], i, j})
			j++
		}
	}
	const ctx = 3
	var out strings.Builder
	for k := 0; k < len(ops); {
		if ops[k].kind == ' ' {
			k++
			continue
		}
		// a hunk: from ctx lines before the change to ctx lines after the last change that is
		// within 2*ctx lines of the previous one
		start := max(0, k-ctx)
		end := k
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run == len(ops) || run-end > 2*ctx {
				end = min(len(ops), end+ctx)
				break
			}
			end = run
		}
		if out.Len() == 0 {
			fmt.Fprintf(&out, "--- %s\n+++ %s\n", nameA, nameB)
		}
		var an, bn int
		for _, o := range ops[start:end] {
			if o.kind != '+' {
				an++
			}
			if o.kind != '-' {
				bn++
			}
		}
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", hunkRange(ops[start].ai, an), hunkRange(ops[start].bi, bn))
		for _, o := range ops[start:end] {
			out.WriteByte(o.kind)
			out.WriteString(o.text)
			out.WriteByte('\n')
		}
		k = end
	}
	return out.String()
}

func hunkRange(start, n int) string {
	if n == 0 {
		return fmt.Sprintf("%d,0", start)
	}
	if n == 1 {
		return fmt.Sprint(start + 1)
	}
	return fmt.Sprintf("%d,%d", start+1, n)
}

func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n"), "\n")
}

// Prefix is where a host's copies of an engine's file are kept.
func Prefix(env, host, engine string) string {
	return fmt.Sprintf("backups/%s/%s/%s/config/%s/", env, host, engine, Name(engine))
}

// CurrentKey is the copy rewritten every day.
func CurrentKey(prefix string) string { return prefix + "current.json" }

// HistoryKey names the copy of a change: history/<UTC ts>-<sha8>.json ("deleted" for a
// deleted file), so the names sort by time.
func HistoryKey(prefix string, t time.Time, sha string) string {
	s := "deleted"
	if len(sha) >= 8 {
		s = sha[:8]
	}
	return prefix + "history/" + t.UTC().Format(TimeFormat) + "-" + s + ".json"
}

// TimeFormat is the time in history keys (and in dbactl config arguments).
const TimeFormat = "20060102T150405Z"

// HistoryTime is the detection time in a history key.
func HistoryTime(key string) (time.Time, bool) {
	i := strings.LastIndex(key, "/history/")
	if i < 0 {
		return time.Time{}, false
	}
	name := key[i+len("/history/"):]
	if len(name) < len(TimeFormat) {
		return time.Time{}, false
	}
	t, err := time.Parse(TimeFormat, name[:len(TimeFormat)])
	return t, err == nil
}
