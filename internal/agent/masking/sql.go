package masking

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bylee5/dbaagent/internal/api"
)

// Column is what the SQL engines know of a column before they mask it.
type Column struct {
	Type     string // information_schema data_type, lower case
	Nullable bool
	MaxLen   int // character_maximum_length; 0 for unbounded text
}

// textTypes are the column types the string methods apply to.
var textTypes = map[string]bool{
	"char": true, "varchar": true, "tinytext": true, "text": true, "mediumtext": true, "longtext": true, // MySQL
	"character": true, "character varying": true, // PostgreSQL (text is above)
	"nchar": true, "nvarchar": true, // SQL Server (char, varchar above)
}

// Dialect writes the SQL of one engine.
type Dialect struct {
	Quote func(string) string // an identifier
	// Hex is the SQL of the sha256 hex digest of salt || col; Lit a string literal or bind.
	Hex func(saltArg, col string) string
	Lit func(string) (sql string, args []any)
	// Len is the character length function; Concat joins strings.
	Len    string
	Concat func(parts ...string) string
	// Repeat repeats a string (REPEAT; SQL Server REPLICATE).
	Repeat string
}

// MySQLDialect binds values with ?.
var MySQLDialect = Dialect{
	Quote:  func(s string) string { return "`" + s + "`" },
	Hex:    func(salt, col string) string { return "SHA2(CONCAT(" + salt + ", " + col + "), 256)" },
	Lit:    func(v string) (string, []any) { return "?", []any{v} },
	Len:    "CHAR_LENGTH",
	Concat: func(p ...string) string { return "CONCAT(" + strings.Join(p, ", ") + ")" },
	Repeat: "REPEAT",
}

// PostgresDialect writes literals (psql has no binds): values are checked to be valid UTF-8
// without control characters (api.ValidateMaskRules) and quotes are doubled.
var PostgresDialect = Dialect{
	Quote: func(s string) string { return `"` + s + `"` },
	Hex: func(salt, col string) string {
		return "encode(sha256(convert_to(" + salt + " || " + col + "::text, 'UTF8')), 'hex')"
	},
	Lit:    func(v string) (string, []any) { return "'" + strings.ReplaceAll(v, "'", "''") + "'", nil },
	Len:    "char_length",
	Concat: func(p ...string) string { return strings.Join(p, " || ") },
	Repeat: "REPEAT",
}

// MSSQLDialect writes N” literals like PostgresDialect. The hash is of the UTF-16 text
// (nvarchar), so the same value masks differently than on MySQL and PostgreSQL. LEN does not
// count trailing spaces: keep_last4 keeps the last four characters before them.
var MSSQLDialect = Dialect{
	Quote: func(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" },
	Hex: func(salt, col string) string {
		return "LOWER(CONVERT(varchar(64), HASHBYTES('SHA2_256', CONCAT(" + salt + ", CAST(" + col + " AS nvarchar(max)))), 2))"
	},
	Lit:    func(v string) (string, []any) { return "N'" + strings.ReplaceAll(v, "'", "''") + "'", nil },
	Len:    "LEN",
	Concat: func(p ...string) string { return "CONCAT(" + strings.Join(p, ", ") + ")" },
	Repeat: "REPLICATE",
}

// SetExpr is the SET expression that masks col, and its bind arguments, or why the rule does
// not fit the column.
func (d Dialect) SetExpr(r api.MaskRule, c Column, salt string) (string, []any, error) {
	col := d.Quote(r.Column)
	if r.Method == api.MaskNull {
		if !c.Nullable {
			return "", nil, fmt.Errorf("%s: the column is NOT NULL; use another method", r)
		}
		return "NULL", nil, nil
	}
	if !textTypes[c.Type] {
		return "", nil, fmt.Errorf("%s: %s column: only null applies to columns that are not text", r, c.Type)
	}
	fits := func(n int) error {
		if c.MaxLen > 0 && n > c.MaxLen {
			return fmt.Errorf("%s: the mask is %d characters, the column holds %d", r, n, c.MaxLen)
		}
		return nil
	}
	saltSQL, args := d.Lit(salt)
	hexOf := d.Hex(saltSQL, col)
	switch r.Method {
	case api.MaskFixed:
		if err := fits(utf8.RuneCountInString(r.Value)); err != nil {
			return "", nil, err
		}
		s, a := d.Lit(r.Value)
		return s, a, nil
	case api.MaskHash:
		n := api.MaskHashLen
		if c.MaxLen > 0 && c.MaxLen < n {
			n = c.MaxLen
		}
		return "LEFT(" + hexOf + ", " + strconv.Itoa(n) + ")", args, nil
	case api.MaskEmail:
		if err := fits(api.MaskEmailLen); err != nil {
			return "", nil, err
		}
		u, ua := d.Lit("u")
		dom, da := d.Lit(api.MaskEmailDomain)
		all := append(append(ua, args...), da...)
		return d.Concat(u, "LEFT("+hexOf+", 10)", dom), all, nil
	case api.MaskKeepLast:
		star, sa := d.Lit("*")
		l := d.Len + "(" + col + ")"
		e := "CASE WHEN " + l + " <= 4 THEN " + col + " ELSE " + d.Concat(d.Repeat+"("+star+", "+l+" - 4)", "RIGHT("+col+", 4)") + " END"
		return e, sa, nil
	}
	return "", nil, fmt.Errorf("%s: unknown method", r)
}
