package logparse

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// NormVersion is the fingerprint rule version written to norm_ver (docs/log-collection.md 6.4).
// 0 marks rows written before C1. Raise it when a rule changes what a fingerprint looks like.
const NormVersion = 1

// MaxFingerprint bounds a fingerprint (6.4): a longer one is cut and the digest is of the cut text.
const MaxFingerprint = 4 << 10

// Digest is the pt-query-digest query ID of a fingerprint (6.4): the MD5 of the text in upper-case
// hex, 32 characters (Percona Toolkit 3.7 make_checksum). Reports print it as 0x + these 32.
// It is "" for an empty fingerprint.
func Digest(fp string) string {
	if fp == "" {
		return ""
	}
	sum := md5.Sum([]byte(fp))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// Fingerprint is the MySQL statement fingerprint, a port of pt-fingerprint 3.7.2
// (QueryRewriter::fingerprint, default options: no --match-md5-checksums, no
// --match-embedded-numbers). Like pt-query-digest reading a slow log, a trailing ";" and the
// whitespace around the statement are dropped first. testdata/fingerprint holds pt-fingerprint's
// own output for the golden test.
func Fingerprint(q string) string {
	q = strings.TrimSpace(q)
	q = strings.TrimSpace(strings.TrimSuffix(q, ";"))
	if q == "" {
		return ""
	}
	return ptFingerprint(q)
}

var (
	rePTDump     = regexp.MustCompile("\\ASELECT /\\*!40001 SQL_NO_CACHE \\*/ \\* FROM `")
	rePTToolkit  = regexp.MustCompile(`/\*\w+\.\w+:[0-9]/[0-9]\*/`)
	rePTCall     = regexp.MustCompile(`(?i)\A\s*(call\s+\S+)\(`)
	rePTInsert   = regexp.MustCompile(`(?is)\A((?:INSERT|REPLACE)(?: IGNORE)?\s+INTO.+?VALUES\s*\(.*?\))\s*,\s*\(`)
	rePTUse      = regexp.MustCompile(`(?i)\Ause \S+(\n?)\z`)
	rePTEscQ1    = regexp.MustCompile(`([^\\])(\\')`)
	rePTEscQ2    = regexp.MustCompile(`([^\\])(\\")`)
	rePTDQ       = regexp.MustCompile(`(?s)([^\\])(".*?[^\\]?")`)
	rePTSQ       = regexp.MustCompile(`(?s)([^\\])('.*?[^\\]?')`)
	rePTBool     = regexp.MustCompile(`(?is)\bfalse\b|\btrue\b`)
	rePTNumber   = regexp.MustCompile(`[0-9+-][0-9a-f.xb+-]*`)
	rePTNumAfter = regexp.MustCompile(`[xb.+-]\?`)
	rePTLead     = regexp.MustCompile(`\A\s+`)
	rePTSpace    = regexp.MustCompile(`[ \n\t\r\f]+`)
	rePTNull     = regexp.MustCompile(`\bnull\b`)
	rePTInList   = regexp.MustCompile(`\b(in|values?)(?:[\s,]*\([\s?,]*\))+`)
	rePTLimit    = regexp.MustCompile(`\blimit \?(?:, ?\?| offset \?)?`)
	rePTOrderBy  = regexp.MustCompile(`(?i)\bORDER BY `)
	rePTAsc      = regexp.MustCompile(`(?i)\A\s+ASC`)
	rePTSelect   = regexp.MustCompile(`\bselect\s`)
	rePTUnion    = regexp.MustCompile(`\A\sunion(?:\sall)?\s`)
)

func ptFingerprint(q string) string {
	if rePTDump.MatchString(q) {
		return "mysqldump"
	}
	if rePTToolkit.MatchString(q) {
		return "percona-toolkit"
	}
	if strings.HasPrefix(q, "administrator command: ") {
		return q
	}
	if m := rePTCall.FindStringSubmatch(q); m != nil {
		return strings.ToLower(m[1])
	}
	if m := rePTInsert.FindStringSubmatch(q); m != nil {
		q = m[1] // shorten multi-value INSERT statements
	}
	q = ptStripMLC(q)
	q = ptStripOLC(q)
	if rePTUse.MatchString(q) {
		return rePTUse.ReplaceAllString(q, "use ?$1")
	}

	q = rePTEscQ1.ReplaceAllString(q, "$1")
	q = rePTEscQ2.ReplaceAllString(q, "$1")
	q = strings.ReplaceAll(q, `\\`, "")
	q = strings.ReplaceAll(q, `\'`, "")
	q = strings.ReplaceAll(q, `\"`, "")
	q = rePTDQ.ReplaceAllString(q, "$1?")
	q = rePTSQ.ReplaceAllString(q, "$1?")

	q = rePTBool.ReplaceAllString(q, "?")
	q = rePTNumber.ReplaceAllString(q, "?")
	q = rePTNumAfter.ReplaceAllString(q, "?")

	q = rePTLead.ReplaceAllString(q, "")
	q = strings.TrimSuffix(q, "\n") // chomp
	q = rePTSpace.ReplaceAllString(q, " ")
	q = strings.ToLower(q)
	q = rePTNull.ReplaceAllString(q, "?")
	q = rePTInList.ReplaceAllString(q, "$1(?+)")
	q = ptCollapseUnion(q)
	if loc := rePTLimit.FindStringIndex(q); loc != nil { // the first LIMIT only, as in Perl
		q = q[:loc[0]] + "limit ?" + q[loc[1]:]
	}
	return ptDropAsc(q)
}

// ptStripMLC removes /*…*/ comments but not /*!version*/ ones: s#/\*[^!].*?\*/##gsm.
func ptStripMLC(q string) string {
	var b strings.Builder
	for i := 0; i < len(q); {
		if i+2 < len(q) && q[i] == '/' && q[i+1] == '*' && q[i+2] != '!' {
			if j := strings.Index(q[i+3:], "*/"); j >= 0 {
				i += 3 + j + 2
				continue
			}
		}
		b.WriteByte(q[i])
		i++
	}
	return b.String()
}

// ptStripOLC removes "--" and "#" comments that run to the end of a line without a quote:
// s/(?:--|#)[^'"\r\n]*(?=[\r\n]|\Z)//g.
func ptStripOLC(q string) string {
	var b strings.Builder
	for i := 0; i < len(q); {
		start := -1
		switch {
		case q[i] == '-' && i+1 < len(q) && q[i+1] == '-':
			start = i + 2
		case q[i] == '#':
			start = i + 1
		}
		if start >= 0 {
			j := start
			for j < len(q) && q[j] != '\'' && q[j] != '"' && q[j] != '\r' && q[j] != '\n' {
				j++
			}
			// \Z: the end, or just before a final newline
			if j == len(q) || q[j] == '\r' || q[j] == '\n' {
				i = j
				continue
			}
		}
		b.WriteByte(q[i])
		i++
	}
	return b.String()
}

// ptCollapseUnion folds repeated identical UNION parts:
// s/\b(select\s.*?)(?:(\sunion(?:\sall)?)\s\1)+/$1 \/*repeat$2*\//g. Go regexp has no back
// references, so the search is done by hand; the shortest select part that repeats wins, then
// as many repeats as follow are taken.
func ptCollapseUnion(q string) string {
	if !strings.Contains(q, " union") {
		return q
	}
	var b strings.Builder
	pos := 0
	for pos < len(q) {
		loc := rePTSelect.FindStringIndex(q[pos:])
		if loc == nil {
			break
		}
		s := pos + loc[0]
		done := false
		// .*? cannot cross a newline; the whitespace is already collapsed
		for e := s + (loc[1] - loc[0]); e <= len(q) && !done; e++ {
			part := q[s:e]
			k, last := e, ""
			for {
				u := rePTUnion.FindString(q[k:])
				if u == "" || !strings.HasPrefix(q[k+len(u):], part) {
					break
				}
				last = strings.TrimSuffix(u, u[len(u)-1:]) // "\sunion(\sall)?" without the last \s
				k += len(u) + len(part)
			}
			if last != "" {
				b.WriteString(q[pos:s])
				b.WriteString(part + " /*repeat" + last + "*/")
				pos, done = k, true
			}
			if e < len(q) && q[e] == '\n' {
				break
			}
		}
		if !done {
			b.WriteString(q[pos : s+1])
			pos = s + 1
		}
	}
	b.WriteString(q[pos:])
	return b.String()
}

// ptDropAsc removes ASC after the first ORDER BY: after m/\bORDER BY /gi,
// 1 while s/\G(.+?)\s+ASC/$1/gi && pos — each match starts where the last one ended.
func ptDropAsc(q string) string {
	loc := rePTOrderBy.FindStringIndex(q)
	if loc == nil {
		return q
	}
	p := loc[1]
	for {
		found := false
		for k := p + 1; k <= len(q); k++ { // (.+?): at least one character, the fewest
			if m := rePTAsc.FindString(q[k:]); m != "" {
				q = q[:k] + q[k+len(m):]
				p, found = k, true
				break
			}
		}
		if !found {
			return q
		}
	}
}

// PGFingerprint is the MySQL fingerprint with $n placeholders and '…'::type casts folded (6.4).
func PGFingerprint(q string) string {
	q = rePGCast.ReplaceAllString(q, "$1")
	q = rePGParam.ReplaceAllString(q, "?")
	return Fingerprint(q)
}

// MSSQLFingerprint is the MySQL fingerprint with N'…' strings and @variables folded (6.4).
func MSSQLFingerprint(q string) string {
	q = reMSSQLN.ReplaceAllString(q, "$1'")
	q = reMSSQLVar.ReplaceAllString(q, "?")
	return Fingerprint(q)
}

var (
	reMSSQLN   = regexp.MustCompile(`(^|[^\w])N'`)
	reMSSQLVar = regexp.MustCompile(`@@?\w+`)
)

// mongoVolatile are command fields that say nothing about the query's shape.
var mongoVolatile = map[string]bool{
	"lsid": true, "$clusterTime": true, "$db": true, "$readPreference": true, "txnNumber": true,
	"autocommit": true, "startTransaction": true, "readConcern": true, "writeConcern": true,
	"comment": true, "maxTimeMS": true, "shardVersion": true, "databaseVersion": true,
	"apiVersion": true, "apiStrict": true, "$audit": true, "$client": true, "client": true,
	"mayBypassWriteBlocking": true, "batchSize": true, "cursor": true, "singleBatch": true,
}

// MongoFingerprint is the MongoDB command fingerprint (6.4): the command name and collection kept,
// every value replaced by ?, keys sorted, volatile fields dropped. "" when cmd is not a document.
func MongoFingerprint(cmd json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(cmd, &m); err != nil {
		return ""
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
	return b.String()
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
				b.WriteString(", ")
			}
			b.WriteString(k)
			b.WriteString(": ")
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
		b.WriteString(strings.Join(parts, ", "))
		b.WriteByte(']')
	default:
		b.WriteByte('?')
	}
}
