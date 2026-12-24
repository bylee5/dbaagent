package logparse

import (
	"regexp"
	"strings"
)

// Passwords in statements (docs/log-collection.md 11.1, 11.2): CREATE USER, ALTER USER, SET
// PASSWORD and GRANT … IDENTIFIED keep the account but lose the secret or its hash, wherever the
// statement shows up (binlog DDL, audit, general, slow, PostgreSQL ALTER ROLE … PASSWORD).

var redactRes = []*regexp.Regexp{
	// IDENTIFIED BY '…', IDENTIFIED WITH plugin BY|AS '…' (also "…", 0x…, X'…')
	regexp.MustCompile(`(?is)(\bIDENTIFIED\s+(?:WITH\s+\S+\s+)?(?:BY|AS)\s+)(?:'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*"|0x[0-9a-f]+|x'[0-9a-f]*')`),
	// PASSWORD('…'), OLD_PASSWORD('…')
	regexp.MustCompile(`(?is)(\bPASSWORD\s*\(\s*)(?:'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*")`),
	// SET PASSWORD [FOR u] = '…'
	regexp.MustCompile(`(?is)(\bSET\s+PASSWORD\b[^=]*=\s*)(?:'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*")`),
	// PostgreSQL: CREATE|ALTER ROLE|USER … [ENCRYPTED] PASSWORD '…'
	regexp.MustCompile(`(?is)(\b(?:ENCRYPTED\s+)?PASSWORD\s+)('(?:[^'\\]|\\.|'')*')`),
	// REPLACE '…' (ALTER USER … IDENTIFIED BY 'new' REPLACE 'old')
	regexp.MustCompile(`(?is)(\bREPLACE\s+)('(?:[^'\\]|\\.|'')*')`),
}

var redactHint = regexp.MustCompile(`(?i)identified|password`)

// Redact replaces the secrets of a statement with '***'.
func Redact(s string) string {
	if !redactHint.MatchString(s) {
		return s
	}
	for i, re := range redactRes {
		if i == 4 && !strings.Contains(strings.ToUpper(s), "IDENTIFIED") {
			continue // REPLACE alone is a statement, not a password
		}
		s = re.ReplaceAllString(s, "${1}'***'")
	}
	return s
}

// redactParser removes passwords from the statements other parsers return.
type redactParser struct{ p Parser }

func (r redactParser) Parse(rec Record) ([]Row, bool) {
	rows, ok := r.p.Parse(rec)
	for _, row := range rows {
		switch x := row.(type) {
		case *QueryRow:
			x.Query = Redact(x.Query)
		case *SlowRow:
			x.Query = Redact(x.Query)
		case *ChangeRow:
			x.Statement = Redact(x.Statement)
		case *LogRow:
			x.Message = Redact(x.Message)
		}
	}
	return rows, ok
}
