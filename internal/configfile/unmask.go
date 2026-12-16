package configfile

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Unmask fills the masked values (Masked) of a copy from the file as it is now, for a restore
// (docs/conf-backup-redesign.md 13): a value is taken from the same place in current (ini
// section and key, env variable, yaml path; the n-th occurrence of a repeated key, else its
// last), and a URI password from the same variable's n-th URI. missing names the masked values
// current has no value for; the copy cannot be restored then. The result is checked: masked
// again with secrets it must give the copy back, or Unmask fails.
func Unmask(format string, secrets []string, copy, current string) (out string, missing []string, err error) {
	if !strings.Contains(copy, Masked) {
		return copy, nil, nil
	}
	switch format {
	case INI:
		out, missing = unmaskINI(copy, current)
	case Env:
		out, missing = unmaskEnv(copy, current)
	case YAML:
		out, missing, err = unmaskYAML(copy, current)
		if err != nil {
			return "", nil, err
		}
	default:
		return copy, nil, nil // text: nothing was masked
	}
	if len(missing) > 0 {
		return "", missing, nil
	}
	if again := RedactAs(format, secrets, out); again != copy {
		return "", nil, fmt.Errorf("the filled-in file does not mask back to the copy (the keys to mask may have changed since)")
	}
	return out, nil, nil
}

// iniKey is a key of an ini file with its section and occurrence.
type iniKey struct{ sec, key string }

func unmaskINI(copy, current string) (string, []string) {
	// the text after "=" of every key line in current, in order
	cur := map[iniKey][]string{}
	sec := ""
	for _, line := range strings.Split(current, "\n") {
		body := strings.TrimRight(line, "\r")
		if s, ok := CnfSection(body); ok {
			sec = s
			continue
		}
		if k, _, ok := CnfLine(body); ok {
			if i := strings.Index(body, "="); i >= 0 {
				cur[iniKey{sec, k}] = append(cur[iniKey{sec, k}], body[i+1:])
			}
		}
	}
	var out strings.Builder
	var missing []string
	seen := map[iniKey]int{}
	sec = ""
	for _, line := range strings.SplitAfter(copy, "\n") {
		body := strings.TrimRight(line, "\r\n")
		if s, ok := CnfSection(body); ok {
			sec = s
		}
		k, v, ok := CnfLine(body)
		if !ok {
			out.WriteString(line)
			continue
		}
		ik := iniKey{sec, k}
		n := seen[ik]
		seen[ik]++
		i := strings.Index(body, "=")
		if v != Masked || i < 0 {
			out.WriteString(line)
			continue
		}
		vals := cur[ik]
		if len(vals) == 0 {
			missing = append(missing, "["+sec+"] "+k)
			continue
		}
		if n >= len(vals) {
			n = len(vals) - 1
		}
		out.WriteString(body[:i+1] + vals[n] + line[len(body):])
	}
	return out.String(), missing
}

func unmaskEnv(copy, current string) (string, []string) {
	cur := map[string][]string{} // the text after "=" of each variable, in order
	for _, line := range strings.Split(current, "\n") {
		body := strings.TrimRight(line, "\r")
		if k, _, ok := EnvLine(body); ok {
			i := strings.Index(body, "=")
			cur[k] = append(cur[k], body[i+1:])
		}
	}
	var out strings.Builder
	var missing []string
	seen := map[string]int{}
	for _, line := range strings.SplitAfter(copy, "\n") {
		body := strings.TrimRight(line, "\r\n")
		k, v, ok := EnvLine(body)
		if !ok {
			out.WriteString(line)
			continue
		}
		n := seen[k]
		seen[k]++
		if !strings.Contains(v, Masked) {
			out.WriteString(line)
			continue
		}
		vals := cur[k]
		if len(vals) == 0 {
			missing = append(missing, k)
			continue
		}
		if n >= len(vals) {
			n = len(vals) - 1
		}
		i := strings.Index(body, "=")
		if v == Masked { // the whole value
			out.WriteString(body[:i+1] + vals[n] + line[len(body):])
			continue
		}
		// URI passwords: the n-th masked one takes the n-th password of the current value
		pw := uriRE.FindAllStringSubmatch(vals[n], -1)
		j, short := 0, false
		filled := uriRE.ReplaceAllStringFunc(body[i+1:], func(m string) string {
			sm := uriRE.FindStringSubmatch(m)
			if sm[2] != Masked {
				return m
			}
			if j >= len(pw) {
				short = true
				return m
			}
			m = sm[1] + pw[j][2] + "@"
			j++
			return m
		})
		if short {
			missing = append(missing, k+" (URI password)")
			continue
		}
		out.WriteString(body[:i+1] + filled + line[len(body):])
	}
	return out.String(), missing
}

// yamlAt is a masked scalar of a yaml copy: where it is and its path.
type yamlAt struct {
	line, col int
	path      []string
}

func unmaskYAML(copy, current string) (string, []string, error) {
	var cdoc, ndoc yaml.Node
	if err := yaml.Unmarshal([]byte(copy), &cdoc); err != nil {
		return "", nil, fmt.Errorf("copy: yaml: %w", err)
	}
	if err := yaml.Unmarshal([]byte(current), &ndoc); err != nil {
		return "", nil, fmt.Errorf("current file: yaml: %w", err)
	}
	var masked []yamlAt
	var walk func(n *yaml.Node, path []string)
	walk = func(n *yaml.Node, path []string) {
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.SequenceNode:
			for i, c := range n.Content {
				walk(c, append(append([]string(nil), path...), strconv.Itoa(i)))
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i+1], append(append([]string(nil), path...), n.Content[i].Value))
			}
		case yaml.ScalarNode:
			if n.Value == Masked {
				masked = append(masked, yamlAt{n.Line, n.Column, path})
			}
		}
	}
	walk(&cdoc, nil)
	lines := strings.SplitAfter(copy, "\n")
	var missing []string
	// right to left within a line, so earlier columns stay put
	for i := len(masked) - 1; i >= 0; i-- {
		m := masked[i]
		v, ok := yamlLookup(&ndoc, m.path)
		if !ok {
			missing = append(missing, strings.Join(m.path, "."))
			continue
		}
		if m.line < 1 || m.line > len(lines) {
			return "", nil, fmt.Errorf("copy: masked value at line %d not found", m.line)
		}
		l := lines[m.line-1]
		c := m.col - 1
		if c < 0 || c > len(l) {
			return "", nil, fmt.Errorf("copy: masked value at line %d not found", m.line)
		}
		var tok string
		for _, t := range []string{`"` + Masked + `"`, `'` + Masked + `'`, Masked} {
			if strings.HasPrefix(l[c:], t) {
				tok = t
				break
			}
		}
		if tok == "" {
			return "", nil, fmt.Errorf("copy: masked value at line %d not found", m.line)
		}
		q, _ := json.Marshal(v) // a JSON string is a YAML double-quoted scalar
		lines[m.line-1] = l[:c] + string(q) + l[c+len(tok):]
	}
	if len(missing) > 0 {
		return "", missing, nil
	}
	return strings.Join(lines, ""), nil, nil
}

// yamlLookup is the scalar at path in a yaml document.
func yamlLookup(n *yaml.Node, path []string) (string, bool) {
	if n.Kind == yaml.DocumentNode {
		if len(n.Content) == 0 {
			return "", false
		}
		n = n.Content[0]
	}
	for _, p := range path {
		switch n.Kind {
		case yaml.MappingNode:
			var next *yaml.Node
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == p {
					next = n.Content[i+1]
				}
			}
			if next == nil {
				return "", false
			}
			n = next
		case yaml.SequenceNode:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(n.Content) {
				return "", false
			}
			n = n.Content[i]
		default:
			return "", false
		}
		if n.Kind == yaml.AliasNode && n.Alias != nil {
			n = n.Alias
		}
	}
	if n.Kind != yaml.ScalarNode || n.Value == Masked {
		return "", false
	}
	return n.Value, true
}
