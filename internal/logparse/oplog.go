package logparse

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// MongoDB oplog summary (docs/log-collection.md 3.2, 6.2, 11.1). Documents are never kept: writes
// add to per-minute counts of (db, collection, op); commands become ddl rows; drops and renames,
// and writes to admin.system.users and admin.system.roles, become security rows without
// credentials.

// OplogPos is an oplog timestamp.
type OplogPos struct {
	T uint32 `json:"t"`
	I uint32 `json:"i"`
}

func (p OplogPos) String() string { return fmt.Sprintf("%d.%d", p.T, p.I) }

// IsZero says whether the position is unset.
func (p OplogPos) IsZero() bool { return p.T == 0 && p.I == 0 }

// OplogSummary turns one server's oplog entries, in order, into change_events rows.
type OplogSummary struct {
	Env, Host, Source string
	Managed           bool
	Close             time.Duration // how long a minute stays open after its end; 1 minute
	// LastClosed is the newest minute already sent; saved with the position (see BinlogSummary).
	LastClosed time.Time

	minutes []*oplogMinute
}

type oplogMinute struct {
	at    time.Time
	start OplogPos
	sums  map[[3]string]*ChangeRow
}

func (s *OplogSummary) meta(ts time.Time, id uint64) Meta {
	return Meta{TS: Time{ts.UTC()}, Env: s.Env, Host: s.Host, Managed: s.Managed, Engine: "mongodb", Source: s.Source, RowID: id}
}

// oplogEntry is the part of an oplog entry the summary reads.
type oplogEntry struct {
	TS   bson.Timestamp `bson:"ts"`
	Op   string         `bson:"op"`
	NS   string         `bson:"ns"`
	O    bson.Raw       `bson:"o"`
	O2   bson.Raw       `bson:"o2"`
	Wall time.Time      `bson:"wall"`
	LSID *struct {
		ID  bson.Binary `bson:"id"`
		UID bson.Binary `bson:"uid"`
	} `bson:"lsid"`
}

// Add takes one oplog entry and returns the rows it completes (commands, security events, big
// transactions). Counts wait for their minute to close (CloseMinutes).
func (s *OplogSummary) Add(raw bson.Raw) ([]Row, OplogPos, error) {
	var e oplogEntry
	if err := bson.Unmarshal(raw, &e); err != nil {
		return nil, OplogPos{}, err
	}
	pos := OplogPos{T: e.TS.T, I: e.TS.I}
	at := e.Wall
	if at.IsZero() {
		at = time.Unix(int64(e.TS.T), 0)
	}
	at = at.UTC()
	if e.Op == "n" || e.Op == "" {
		return nil, pos, nil
	}
	m := s.minute(at, pos)
	sess := session(e.LSID)
	return s.entry(m, e, at, pos, sess, uint64(len(raw)), ""), pos, nil
}

func session(l *struct {
	ID  bson.Binary `bson:"id"`
	UID bson.Binary `bson:"uid"`
}) string {
	if l == nil {
		return ""
	}
	s := hex.EncodeToString(l.ID.Data)
	if len(l.UID.Data) > 0 {
		s += " uid:" + hex.EncodeToString(l.UID.Data)
	}
	return s
}

func (s *OplogSummary) minute(at time.Time, pos OplogPos) *oplogMinute {
	if s.Close == 0 {
		s.Close = time.Minute
	}
	m := at.Truncate(time.Minute)
	if !s.LastClosed.IsZero() && !m.After(s.LastClosed) {
		m = s.LastClosed.Add(time.Minute)
	}
	if n := len(s.minutes); n > 0 {
		last := s.minutes[n-1]
		if !m.After(last.at) {
			return last
		}
	}
	om := &oplogMinute{at: m, start: pos, sums: map[[3]string]*ChangeRow{}}
	s.minutes = append(s.minutes, om)
	return om
}

// entry handles one entry; sub is set for an operation inside applyOps ("<pos>/<n>").
func (s *OplogSummary) entry(m *oplogMinute, e oplogEntry, at time.Time, pos OplogPos, sess string, size uint64, sub string) []Row {
	db, coll, _ := strings.Cut(e.NS, ".")
	id := pos.String() + sub
	switch e.Op {
	case "i", "u", "d":
		op := map[string]string{"i": "insert", "u": "update", "d": "delete"}[e.Op]
		s.count(m, db, coll, op, size)
		if db == "admin" && (coll == "system.users" || coll == "system.roles") {
			r := &ChangeRow{Kind: ChangeSecurity, Category: CatUserAdmin, DB: db, Object: coll, Op: op, Events: 1, Rows: 1,
				Pos: id, Session: sess, Statement: userAdminText(op, coll, e.O, e.O2)}
			r.Meta = s.meta(at, RowID(s.Host, s.Source, id))
			return []Row{r}
		}
	case "c":
		return s.command(m, e, db, at, pos, sess, size, id)
	}
	return nil
}

func (s *OplogSummary) count(m *oplogMinute, db, coll, op string, size uint64) {
	k := [3]string{db, coll, op}
	sum := m.sums[k]
	if sum == nil {
		sum = &ChangeRow{Kind: ChangeSummary, DB: db, Object: coll, Op: op, Pos: m.start.String()}
		sum.Meta = s.meta(m.at, RowID(s.Host, s.Source, m.at.Format(time.RFC3339), db, coll, op))
		m.sums[k] = sum
	}
	sum.Events++
	sum.Rows++
	sum.Bytes += size
}

func (s *OplogSummary) command(m *oplogMinute, e oplogEntry, db string, at time.Time, pos OplogPos, sess string, size uint64, id string) []Row {
	elems, err := e.O.Elements()
	if err != nil || len(elems) == 0 {
		return nil
	}
	name := elems[0].Key()
	switch name {
	case "applyOps":
		arr, ok := elems[0].Value().ArrayOK()
		if !ok {
			return nil
		}
		vals, _ := arr.Values()
		var out []Row
		var n, bytes uint64
		per := map[string]uint64{}
		for i, v := range vals {
			doc, ok := v.DocumentOK()
			if !ok {
				continue
			}
			var in oplogEntry
			if bson.Unmarshal(doc, &in) != nil {
				continue
			}
			n++
			bytes += uint64(len(doc))
			per[in.NS+" "+in.Op]++
			out = append(out, s.entry(m, in, at, pos, sess, uint64(len(doc)), fmt.Sprintf("/%d", i))...)
		}
		if n >= BigTxnRows || bytes >= BigTxnBytes {
			keys := make([]string, 0, len(per))
			for k := range per {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool { return per[keys[i]] > per[keys[j]] })
			var parts []string
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s %d", k, per[k]))
			}
			stmt, cut := Clip(strings.Join(parts, ", "), 4096)
			r := &ChangeRow{Kind: ChangeBigTxn, DB: db, Op: "txn", Events: 1, Rows: n, Bytes: bytes, Pos: id, Session: sess, Statement: stmt, Truncated: cut}
			r.Meta = s.meta(at, RowID(s.Host, s.Source, id, "big"))
			out = append(out, r)
		}
		return out
	case "commitTransaction", "abortTransaction", "startIndexBuild", "abortIndexBuild":
		return nil
	}
	kind, cat := ChangeDDL, ""
	obj := ""
	if v, ok := elems[0].Value().StringValueOK(); ok {
		obj = v
	}
	switch name {
	case "dropDatabase":
		kind, cat = ChangeSecurity, CatDestroy
	case "drop", "renameCollection":
		kind, cat = ChangeSecurity, CatDestroy
		if name == "renameCollection" {
			_, obj, _ = strings.Cut(obj, ".")
		}
	}
	text, cut := Clip(e.O.String(), MaxStatement)
	r := &ChangeRow{Kind: kind, Category: cat, DB: db, Object: obj, Op: name, Events: 1, Bytes: size, Pos: id, Session: sess, Statement: text, Truncated: cut}
	r.Meta = s.meta(at, RowID(s.Host, s.Source, id))
	return []Row{r}
}

// userAdminText describes a write to system.users or system.roles: names, database and roles
// only; credentials and other fields are left out.
func userAdminText(op, coll string, o, o2 bson.Raw) string {
	var d struct {
		ID    string `bson:"_id"`
		User  string `bson:"user"`
		Role  string `bson:"role"`
		DB    string `bson:"db"`
		Roles []struct {
			Role string `bson:"role"`
			DB   string `bson:"db"`
		} `bson:"roles"`
	}
	_ = bson.Unmarshal(o, &d)
	// an update is a diff ($v: 2): the changed fields are under diff.u (set) and diff.i (insert)
	var diff struct {
		Diff struct {
			U bson.Raw `bson:"u"`
			I bson.Raw `bson:"i"`
		} `bson:"diff"`
	}
	if bson.Unmarshal(o, &diff) == nil {
		for _, part := range []bson.Raw{diff.Diff.U, diff.Diff.I} {
			if len(part) > 0 {
				_ = bson.Unmarshal(part, &d)
			}
		}
	}
	if d.ID == "" && len(o2) > 0 {
		var k struct {
			ID string `bson:"_id"`
		}
		_ = bson.Unmarshal(o2, &k)
		d.ID = k.ID
	}
	name := d.User
	if name == "" {
		name = d.Role
	}
	if name == "" {
		name = d.ID
	}
	var roles []string
	for _, r := range d.Roles {
		roles = append(roles, r.Role+"@"+r.DB)
	}
	what := "user"
	if coll == "system.roles" {
		what = "role"
	}
	t := fmt.Sprintf("%s %s %s", op, what, name)
	if d.DB != "" {
		t += " db " + d.DB
	}
	if len(roles) > 0 {
		t += " roles " + strings.Join(roles, ",")
	}
	return t
}

// CloseMinutes returns the summary rows of minutes that are over (see BinlogSummary).
func (s *OplogSummary) CloseMinutes(now time.Time, all bool) []Row {
	var out []Row
	for len(s.minutes) > 0 {
		m := s.minutes[0]
		if !all && len(s.minutes) == 1 && now.Before(m.at.Add(time.Minute+s.Close)) {
			break
		}
		keys := make([][3]string, 0, len(m.sums))
		for k := range m.sums {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
		for _, k := range keys {
			out = append(out, m.sums[k])
		}
		s.LastClosed = m.at
		s.minutes = s.minutes[1:]
	}
	return out
}

// Resume is the timestamp to read from again (inclusive) after a restart: the first entry of
// the oldest open minute; zero when none is open (read after the last entry).
func (s *OplogSummary) Resume() OplogPos {
	if len(s.minutes) > 0 {
		return s.minutes[0].start
	}
	return OplogPos{}
}
