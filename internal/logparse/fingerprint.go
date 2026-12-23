package logparse

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/cespare/xxhash/v2"
)

// Fingerprint is the MySQL statement fingerprint (6.4): literals become ?, IN and VALUES lists
// fold, comments go, whitespace collapses, letters go lower case. It returns the xxhash64 of the
// text and the text.
func Fingerprint(q string) (uint64, string) {
	t := fpText(q)
	if t == "" {
		return 0, ""
	}
	return xxhash.Sum64String(t), t
}

var (
	reFPIn     = regexp.MustCompile(`\bin\s*\(\s*\?(?:\s*,\s*\?)*\s*\)`)
	reFPValues = regexp.MustCompile(`\b(values?)\s*\((?:\s*\?\s*,?)+\)(?:\s*,\s*\((?:\s*\?\s*,?)+\))*`)
	reFPSpace  = regexp.MustCompile(`\s+`)
)

func fpText(q string) string {
	var b strings.Builder
	b.Grow(len(q))
	n := len(q)
	prevIdent := false // the byte before was part of a word: a digit there is not a literal
	for i := 0; i < n; i++ {
		c := q[i]
		switch {
		case c == '/' && i+1 < n && q[i+1] == '*':
			j := strings.Index(q[i+2:], "*/")
			if j < 0 {
				i = n
			} else {
				i += j + 3
			}
			b.WriteByte(' ')
			prevIdent = false
			continue
		case c == '-' && i+2 < n && q[i+1] == '-' && (q[i+2] == ' ' || q[i+2] == '\t'), c == '#':
			j := strings.IndexByte(q[i:], '\n')
			if j < 0 {
				i = n
			} else {
				i += j
			}
			b.WriteByte(' ')
			prevIdent = false
			continue
		case c == '\'' || c == '"':
			i = skipQuoted(q, i, c)
			b.WriteByte('?')
			prevIdent = false
			continue
		case c == '`':
			j := strings.IndexByte(q[i+1:], '`')
			if j < 0 {
				j = n - i - 1
			}
			b.WriteString(strings.ToLower(q[i+1 : i+1+j]))
			i += j + 1
			prevIdent = true
			continue
		case c >= '0' && c <= '9' && !prevIdent:
			j := i
			if c == '0' && j+1 < n && (q[j+1] == 'x' || q[j+1] == 'X') {
				j += 2
				for j < n && isHex(q[j]) {
					j++
				}
			} else {
				for j < n && (q[j] >= '0' && q[j] <= '9' || q[j] == '.') {
					j++
				}
				if j < n && (q[j] == 'e' || q[j] == 'E') {
					k := j + 1
					if k < n && (q[k] == '+' || q[k] == '-') {
						k++
					}
					if k < n && q[k] >= '0' && q[k] <= '9' {
						j = k
						for j < n && q[j] >= '0' && q[j] <= '9' {
							j++
						}
					}
				}
			}
			b.WriteByte('?')
			i = j - 1
			prevIdent = false
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		prevIdent = c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c >= 0x80
		b.WriteByte(c)
	}
	s := reFPSpace.ReplaceAllString(b.String(), " ")
	s = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), ";"))
	s = reFPIn.ReplaceAllString(s, "in(?+)")
	s = reFPValues.ReplaceAllString(s, "$1(?+)")
	return s
}

// skipQuoted returns the index of the quote that closes the literal opened at i.
func skipQuoted(q string, i int, quote byte) int {
	for j := i + 1; j < len(q); j++ {
		switch q[j] {
		case '\\':
			j++
		case quote:
			if j+1 < len(q) && q[j+1] == quote {
				j++
				continue
			}
			return j
		}
	}
	return len(q) - 1
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// mongoVolatile are command fields that say nothing about the query's shape.
var mongoVolatile = map[string]bool{
	"lsid": true, "$clusterTime": true, "$db": true, "$readPreference": true, "txnNumber": true,
	"autocommit": true, "startTransaction": true, "readConcern": true, "writeConcern": true,
	"comment": true, "maxTimeMS": true, "shardVersion": true, "databaseVersion": true,
	"apiVersion": true, "apiStrict": true, "$audit": true, "$client": true, "client": true,
	"mayBypassWriteBlocking": true, "batchSize": true, "cursor": true, "singleBatch": true,
}

// MongoFingerprint is the MongoDB command fingerprint (6.4): the command name and collection kept,
// every value replaced by ?, keys sorted, volatile fields dropped.
func MongoFingerprint(cmd json.RawMessage) (uint64, string) {
	var m map[string]any
	if err := json.Unmarshal(cmd, &m); err != nil {
		return 0, ""
	}
	name := firstKey(cmd)
	var b strings.Builder
	b.WriteString(name)
	if coll, ok := m[name].(string); ok {
		b.WriteByte(' ')
		b.WriteString(coll)
	}
	delete(m, name)
	for k := range m {
		if mongoVolatile[k] {
			delete(m, k)
		}
	}
	b.WriteByte(' ')
	shape(&b, m)
	t := b.String()
	return xxhash.Sum64String(t), t
}

func shape(b *strings.Builder, v any) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(k)
			b.WriteByte(':')
			shape(b, x[k])
		}
		b.WriteByte('}')
	case []any:
		// a list of values folds to one ?; a list of documents keeps each distinct shape once
		seen := map[string]bool{}
		var parts []string
		for _, e := range x {
			var eb strings.Builder
			shape(&eb, e)
			if s := eb.String(); !seen[s] {
				seen[s] = true
				parts = append(parts, s)
			}
		}
		b.WriteByte('[')
		b.WriteString(strings.Join(parts, ","))
		b.WriteByte(']')
	default:
		b.WriteByte('?')
	}
}
