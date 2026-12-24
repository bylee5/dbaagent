package logparse

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// Message fingerprint rules (docs/log-collection.md 6.4): values that change from line to line
// become ?, in this order, so that lines of one kind share a fingerprint. Letters keep their case
// and error codes stay (they say what kind of line it is).
var (
	// error codes are kept: [MY-010926], ER_…, "Error: 18456"
	reMsgKeep = regexp.MustCompile(`\bMY-\d+\b|\bER_[A-Z0-9_]+\b|\bError: \d+`)
	reMsgDate = regexp.MustCompile(
		`\b\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2}(?:[.,]\d+)?)?(?:Z|[+-]\d{2}:?\d{2})?)?` +
			`|\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) {1,2}\d{1,2} \d{2}:\d{2}:\d{2}\b` +
			`|\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	reMsgID = regexp.MustCompile(
		`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(?::\d+(?:-\d+)?)*` +
			`|\b0[xX][0-9a-fA-F]+\b` +
			`|\b[0-9a-fA-F]*[0-9][0-9a-fA-F]*[a-fA-F][0-9a-fA-F]*\b|\b[0-9a-fA-F]*[a-fA-F][0-9a-fA-F]*[0-9][0-9a-fA-F]*\b`)
	reMsgIP = regexp.MustCompile(
		`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b` +
			`|\[?\b(?:[0-9a-fA-F]{1,4}:){3,7}[0-9a-fA-F]{1,4}\b\]?(?::\d+)?|::1\b`)
	reMsgQuote = regexp.MustCompile("'[^']*'|\"[^\"]*\"|`[^`]*`")
	reMsgNum   = regexp.MustCompile(`\b\d+(?:\.\d+)?(?:[a-zA-Z]{1,3})?\b`)
)

// keepMark is the first private-use rune that holds a kept error code while the rules run.
const keepMark = 0xE000

// MessagePrint is the fingerprint of a log message that is not a query (6.4).
func MessagePrint(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	var kept []string
	msg = reMsgKeep.ReplaceAllStringFunc(msg, func(s string) string {
		kept = append(kept, s)
		return string(rune(keepMark + len(kept) - 1)) // a private-use rune: no rule touches it
	})
	msg = reMsgDate.ReplaceAllString(msg, "?")
	msg = replaceHex(msg)
	msg = reMsgIP.ReplaceAllString(msg, "?")
	msg = reMsgQuote.ReplaceAllString(msg, "?")
	msg = reMsgNum.ReplaceAllString(msg, "?")
	if len(kept) > 0 {
		var b strings.Builder
		for _, c := range msg {
			if i := int(c) - keepMark; i >= 0 && i < len(kept) {
				b.WriteString(kept[i])
			} else {
				b.WriteRune(c)
			}
		}
		msg = b.String()
	}
	return msg
}

// replaceHex applies the id rule: UUIDs and GTIDs, 0x… and hex strings longer than 8 characters
// that mix digits and letters (plain words such as "facade" stay).
func replaceHex(s string) string {
	return reMsgID.ReplaceAllStringFunc(s, func(m string) string {
		if strings.Contains(m, "-") || strings.HasPrefix(m, "0x") || strings.HasPrefix(m, "0X") || len(m) > 8 {
			return "?"
		}
		return m
	})
}

// MongoMessagePrint is the fingerprint of a mongod JSON log line (6.4): the msg by the message
// rules and the attr key names, without their values.
func MongoMessagePrint(msg string, attr map[string]json.RawMessage) string {
	fp := MessagePrint(msg)
	if len(attr) == 0 {
		return fp
	}
	keys := make([]string, 0, len(attr))
	for k := range attr {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fp + " {attr: " + strings.Join(keys, ", ") + "}"
}

// Norm is the fingerprint, digest and rule version every row carries (6.4, LA44).
type Norm struct {
	Fingerprint string `json:"fingerprint"`
	Digest      string `json:"digest"`
	NormVer     uint8  `json:"norm_ver"`
}

// SetPrint stores fp (cut to MaxFingerprint), its digest and the rule version.
func (n *Norm) SetPrint(fp string) {
	fp, _ = Clip(fp, MaxFingerprint)
	n.Fingerprint, n.Digest, n.NormVer = fp, Digest(fp), NormVersion
}

// Normalize fills the fingerprint, digest and norm_ver of a row from its text (6.4): queries by
// the engine's query rules, messages by the message rules. A fingerprint a parser already set
// (mongod messages) is kept. Batch.Add calls it, so every row an agent sends has the three.
func Normalize(r Row) {
	switch x := r.(type) {
	case *LogRow:
		fp := x.Fingerprint
		if fp == "" {
			fp = MessagePrint(x.Message)
		}
		x.SetPrint(fp)
	case *SlowRow:
		x.SetPrint(queryPrint(x.Engine, x.Query, x.Fingerprint))
	case *QueryRow:
		if x.Op == OpFailedConnect {
			x.SetPrint("")
			return
		}
		x.SetPrint(queryPrint(x.Engine, x.Query, x.Fingerprint))
	case *ChangeRow:
		x.SetPrint(queryPrint(x.Engine, x.Statement, x.Fingerprint))
	}
}

func queryPrint(engine, q, preset string) string {
	if preset != "" || q == "" {
		return preset
	}
	switch engine {
	case "mongodb":
		if fp := MongoFingerprint(json.RawMessage(q)); fp != "" {
			return fp
		}
		return MessagePrint(q)
	case "postgresql":
		return PGFingerprint(q)
	case "mssql":
		return MSSQLFingerprint(q)
	}
	return Fingerprint(q)
}
