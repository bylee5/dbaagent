package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Masking methods (docs/masking.md 3). Every method keeps NULL as NULL.
const (
	MaskNull     = "null"       // NULL
	MaskFixed    = "fixed"      // the rule's value
	MaskHash     = "hash"       // the first 16 hex digits of sha256(salt + value)
	MaskEmail    = "email"      // u<10 hex digits>@example.invalid
	MaskKeepLast = "keep_last4" // * for every character but the last four
)

// MaskMethods are the methods in the order screens list them.
var MaskMethods = []string{MaskHash, MaskEmail, MaskKeepLast, MaskFixed, MaskNull}

// MaskHashLen is the length of a hash mask (shorter when the column is shorter).
const MaskHashLen = 16

// MaskEmailDomain is the domain of email masks: .invalid never resolves (RFC 2606).
const MaskEmailDomain = "@example.invalid"

// MaskRule masks one column of the restored data.
type MaskRule struct {
	// DB is the MySQL schema, the MongoDB database, the PostgreSQL or SQL Server database.
	DB string `json:"db"`
	// Table is the table or collection; for PostgreSQL and SQL Server schema.table (public or
	// dbo when no schema).
	Table string `json:"table"`
	// Column is the column, or the field of a MongoDB document (a.b for a nested one).
	Column string `json:"column"`
	Method string `json:"method"`
	Value  string `json:"value,omitempty"` // fixed
}

func (r MaskRule) String() string { return r.DB + "." + r.Table + "." + r.Column + "=" + r.Method }

// MaskSet is a named list of rules for one engine, picked when another env's backup is
// restored (docs/masking.md 2).
type MaskSet struct {
	Name      string     `json:"name"`
	Engine    string     `json:"engine"`
	Rules     []MaskRule `json:"rules"`
	Note      string     `json:"note,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt time.Time  `json:"updated_at,omitzero"`
}

// MaskResult is what a restore masked.
type MaskResult struct {
	Set     string         `json:"set,omitempty"`
	Columns []MaskedColumn `json:"columns"`
}

// MaskedColumn is one rule's outcome: the rows changed, or why it was skipped (the table was
// not restored).
type MaskedColumn struct {
	Rule    string `json:"rule"`
	Rows    int64  `json:"rows"`
	Skipped string `json:"skipped,omitempty"`
}

var (
	maskSetName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	maskIdent   = regexp.MustCompile(`^[A-Za-z0-9_$]{1,64}$`)
	maskField   = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}(\.[A-Za-z0-9_]{1,64}){0,7}$`)
)

// ValidMaskSetName reports whether name may name a mask set.
func ValidMaskSetName(name string) bool { return maskSetName.MatchString(name) }

// Validate checks a set before it is stored and before a job uses it.
func (s MaskSet) Validate() error {
	if !ValidMaskSetName(s.Name) {
		return fmt.Errorf("mask set name %q: lowercase letters, digits, - and _ (at most 64)", s.Name)
	}
	switch s.Engine {
	case EngineMySQL, EngineMongoDB, EnginePostgreSQL, EngineMSSQL:
	default:
		return fmt.Errorf("mask set %s: engine must be mysql, mongodb, postgresql or mssql", s.Name)
	}
	if len(s.Rules) == 0 {
		return fmt.Errorf("mask set %s has no rules", s.Name)
	}
	if len(s.Rules) > 500 {
		return fmt.Errorf("mask set %s: at most 500 rules", s.Name)
	}
	return ValidateMaskRules(s.Engine, s.Rules)
}

// ValidateMaskRules checks the names and methods of rules for engine.
func ValidateMaskRules(engine string, rules []MaskRule) error {
	seen := map[string]bool{}
	for _, r := range rules {
		key := r.DB + "." + r.Table + "." + r.Column
		if seen[key] {
			return fmt.Errorf("rule %s: the column is masked twice", key)
		}
		seen[key] = true
		if !maskIdent.MatchString(r.DB) {
			return fmt.Errorf("rule %s: bad database name %q", key, r.DB)
		}
		table := r.Table
		if engine == EnginePostgreSQL || engine == EngineMSSQL {
			if s, t, ok := strings.Cut(table, "."); ok {
				if !maskIdent.MatchString(s) {
					return fmt.Errorf("rule %s: bad schema name %q", key, s)
				}
				table = t
			}
		}
		if !maskIdent.MatchString(table) {
			return fmt.Errorf("rule %s: bad table name %q", key, r.Table)
		}
		if engine == EngineMongoDB {
			if !maskField.MatchString(r.Column) || r.Column == "_id" || strings.HasPrefix(r.Column, "_id.") {
				return fmt.Errorf("rule %s: bad field %q (not _id)", key, r.Column)
			}
		} else if !maskIdent.MatchString(r.Column) {
			return fmt.Errorf("rule %s: bad column name %q", key, r.Column)
		}
		switch r.Method {
		case MaskFixed:
			if err := validMaskValue(r.Value); err != nil {
				return fmt.Errorf("rule %s: %w", key, err)
			}
		case MaskNull, MaskHash, MaskEmail, MaskKeepLast:
			if r.Value != "" {
				return fmt.Errorf("rule %s: only fixed takes a value", key)
			}
		default:
			return fmt.Errorf("rule %s: method must be one of %s", key, strings.Join(MaskMethods, ", "))
		}
	}
	return nil
}

func validMaskValue(v string) error {
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > 100 {
		return errors.New("fixed value: valid UTF-8, at most 100 characters")
	}
	for _, c := range v {
		if unicode.IsControl(c) {
			return errors.New("fixed value: no control characters")
		}
	}
	return nil
}

// MaskString is a method applied to one non-NULL value, the way the SQL engines compute it:
// the agent uses it for MongoDB and tests compare the SQL with it. maxLen bounds hash (0 no
// bound).
func MaskString(method, value, fixed, salt string, maxLen int) (string, error) {
	switch method {
	case MaskFixed:
		return fixed, nil
	case MaskHash:
		h := maskHex(salt, value)
		n := MaskHashLen
		if maxLen > 0 && maxLen < n {
			n = maxLen
		}
		return h[:n], nil
	case MaskEmail:
		return "u" + maskHex(salt, value)[:10] + MaskEmailDomain, nil
	case MaskKeepLast:
		r := []rune(value)
		if len(r) <= 4 {
			return value, nil
		}
		return strings.Repeat("*", len(r)-4) + string(r[len(r)-4:]), nil
	}
	return "", fmt.Errorf("method %q has no string form", method)
}

func maskHex(salt, value string) string {
	s := sha256.Sum256([]byte(salt + value))
	return hex.EncodeToString(s[:])
}

// MaskEmailLen is the length of an email mask.
var MaskEmailLen = len("u") + 10 + len(MaskEmailDomain)
