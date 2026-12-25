package configfile

import (
	"bufio"
	"fmt"
	"regexp"
	"strings"

	"github.com/bylee5/dbaagent/internal/catalog"
	"gopkg.in/yaml.v3"
)

// Formats other than the engines' files (docs/conf-backup-redesign.md 3.3).
const (
	INI  = catalog.FormatINI
	YAML = catalog.FormatYAML
	Env  = catalog.FormatEnv
	Text = catalog.FormatText
)

// EngineFormat is the format of an engine's server file.
func EngineFormat(engine string) string {
	switch engine {
	case MySQL:
		return INI
	case MongoDB:
		return YAML
	case "mssql": // mssql-config.txt, made by the agent (docs/windows-mssql.md 5.4)
		return INI
	}
	return ""
}

// Secret reports whether a key holds one of the fragments (any case).
func Secret(fragments []string) func(string) bool {
	low := make([]string, len(fragments))
	for i, f := range fragments {
		low[i] = strings.ToLower(f)
	}
	return func(k string) bool {
		k = strings.ToLower(k)
		for _, f := range low {
			if f != "" && strings.Contains(k, f) {
				return true
			}
		}
		return false
	}
}

// RedactAs hides the values of the keys holding one of the secret fragments in a file of the
// given format, and the password of every URI (scheme://user:password@host) in an env file. A
// text file is returned as it is: its keys are unknown (the policy form warns about it).
func RedactAs(format string, secrets []string, content string) string {
	secret := Secret(secrets)
	switch format {
	case INI:
		return redactINI(content, secret)
	case YAML:
		return redactYAMLWith(content, secret)
	case Env:
		return redactEnv(content, secret)
	}
	return content
}

func redactINI(content string, secret func(string) bool) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(content, "\n") {
		body := strings.TrimRight(line, "\r\n")
		if k, _, ok := CnfLine(body); ok && secret(k) {
			if i := strings.Index(body, "="); i >= 0 {
				out.WriteString(body[:i+1] + " " + Masked + line[len(body):])
				continue
			}
		}
		out.WriteString(line)
	}
	return out.String()
}

// yamlKeyRE matches a block-style "key: value" line.
var yamlKeyRE = regexp.MustCompile(`^(\s*(?:-\s+)?["']?)([A-Za-z0-9_.-]+)(["']?\s*:)(\s*)(\S.*)$`)

func redactYAMLWith(content string, secret func(string) bool) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(content, "\n") {
		body := strings.TrimRight(line, "\r\n")
		if m := yamlKeyRE.FindStringSubmatch(body); m != nil && secret(m[2]) && !strings.HasPrefix(strings.TrimSpace(m[5]), "#") {
			out.WriteString(m[1] + m[2] + m[3] + ` "` + Masked + `"` + line[len(body):]) // quoted: a bare * starts an alias
			continue
		}
		out.WriteString(line)
	}
	s := out.String()
	// flow style ({bind: {queryPassword: x}}) or a value on the next line: the lines above do
	// not see it, so mask the parsed document instead (formatting is lost, the secret too)
	var doc yaml.Node
	if yaml.Unmarshal([]byte(s), &doc) != nil {
		return s // not YAML: nothing parseable can be masked better
	}
	if !maskNodeWith(&doc, false, secret) {
		return s
	}
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if enc.Encode(&doc) != nil {
		return s
	}
	return b.String()
}

// maskNodeWith masks the unmasked secret scalars under n and reports whether it changed any.
func maskNodeWith(n *yaml.Node, secret bool, isSecret func(string) bool) bool {
	changed := false
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			changed = maskNodeWith(c, secret, isSecret) || changed
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			changed = maskNodeWith(n.Content[i+1], secret || isSecret(n.Content[i].Value), isSecret) || changed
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

// EnvLine splits a KEY=value line of an environment file ("export " allowed). ok is false for
// blank lines and comments.
func EnvLine(line string) (key, val string, ok bool) {
	t := strings.TrimSpace(line)
	if t == "" || t[0] == '#' {
		return "", "", false
	}
	t = strings.TrimPrefix(t, "export ")
	k, v, has := strings.Cut(t, "=")
	if !has {
		return "", "", false
	}
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = v[1 : len(v)-1]
	}
	return strings.TrimSpace(k), v, true
}

// uriRE finds scheme://user:password@ in a value.
var uriRE = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s:/@"']+:)([^\s@/"']+)@`)

func redactEnv(content string, secret func(string) bool) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(content, "\n") {
		body := strings.TrimRight(line, "\r\n")
		k, v, ok := EnvLine(body)
		switch {
		case ok && secret(k):
			i := strings.Index(body, "=")
			q := ""
			if r := strings.TrimSpace(body[i+1:]); len(r) > 0 && (r[0] == '"' || r[0] == '\'') {
				q = r[:1]
			}
			out.WriteString(body[:i+1] + q + Masked + q + line[len(body):])
		case ok && uriRE.MatchString(v):
			out.WriteString(uriRE.ReplaceAllString(body, "${1}"+Masked+"@") + line[len(body):])
		default:
			out.WriteString(line)
		}
	}
	return out.String()
}

// HasOptions says whether a format compares option by option (text compares lines only).
func HasOptions(format string) bool { return format == INI || format == YAML || format == Env }

// OptionsAs flattens a copy of the given format into comparable options: ini "[section] key"
// (the last value wins), yaml the dotted path, env the variable. A text file has none.
func OptionsAs(format, content string) (map[string]string, error) {
	opts := map[string]string{}
	switch format {
	case INI:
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
	case YAML:
		var m any
		if err := yaml.Unmarshal([]byte(content), &m); err != nil {
			return nil, fmt.Errorf("yaml: %w", err)
		}
		flatten("", m, opts)
		return opts, nil
	case Env:
		for _, line := range strings.Split(content, "\n") {
			if k, v, ok := EnvLine(line); ok {
				opts[k] = v
			}
		}
		return opts, nil
	case Text, "":
		return opts, nil
	}
	return nil, fmt.Errorf("unknown format %q", format)
}

// FileID names a file in bucket keys: its absolute path with "/" escaped
// (etc%2Fmysqld-exporter%2Fmy.cnf), so files of the same name never meet.
func FileID(path string) string {
	return strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", "%2F")
}

// FilePrefix is where a host's copies of a file are kept: an engine's server file where the
// config history always kept it, any other file under conf/<package>/<file id>/
// (docs/conf-backup-redesign.md 6.1).
func FilePrefix(env, host, pkg, path, engine string) string {
	if engine != "" {
		return Prefix(env, host, engine)
	}
	return fmt.Sprintf("backups/%s/%s/conf/%s/%s/", env, host, pkg, FileID(path))
}

// HostConfPrefix holds the copies of every file of a host but the engines' files.
func HostConfPrefix(env, host string) string { return fmt.Sprintf("backups/%s/%s/conf/", env, host) }

// PrefixOf is the file prefix of a history or current key ("" if it is neither).
func PrefixOf(key string) string {
	if i := strings.LastIndex(key, "/history/"); i >= 0 {
		return key[:i+1]
	}
	if strings.HasSuffix(key, "/current.json") {
		return strings.TrimSuffix(key, "current.json")
	}
	return ""
}

// Forbidden says why a path may not be conf-backed up ("" if it may): it must be a file under
// /etc/ and not a secret (docs/conf-backup-redesign.md 3.1, 3.2).
func Forbidden(path string) string {
	switch {
	case !strings.HasPrefix(path, "/etc/") || strings.Contains(path, "/../") || strings.HasSuffix(path, "/.."):
		return "only files under /etc/ are conf-backed up"
	case strings.HasPrefix(path, "/etc/dba-agent/secrets/"):
		return "the agent's secrets are never copied"
	case strings.HasSuffix(path, ".key"), strings.HasSuffix(path, ".pem"), strings.HasSuffix(path, ".p12"),
		strings.Contains(strings.ToLower(path), "keyfile"), strings.Contains(strings.ToLower(path), "vault"):
		return "keys and vault files are never copied"
	case strings.HasPrefix(path, "/etc/alertmanager/") && strings.HasSuffix(path, ".url"),
		path == "/etc/prometheus/dba-sd.token", strings.HasSuffix(path, ".token"):
		return "files that hold only a secret are never copied"
	}
	return ""
}
