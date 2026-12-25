package credrotate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

type fakeEscrow struct {
	vals map[string][]string // name → versions (index+1)
	fail bool
}

func (f *fakeEscrow) PutSecret(_ context.Context, name, v string) (int, error) {
	if f.fail {
		return 0, errors.New("controller down")
	}
	f.vals[name] = append(f.vals[name], v)
	return len(f.vals[name]), nil
}

func (f *fakeEscrow) GetSecret(_ context.Context, name string, ver int) (api.SecretValue, error) {
	vs := f.vals[name]
	if len(vs) == 0 {
		return api.SecretValue{}, errors.New("not found")
	}
	if ver == 0 {
		ver = len(vs)
	}
	return api.SecretValue{Name: name, Version: ver, Value: vs[ver-1]}, nil
}

func (f *fakeEscrow) latest(name string) string { return f.vals[name][len(f.vals[name])-1] }

type fakeDB struct {
	db, file  map[string]string // account → password in the database / local file
	failApply string            // account whose Apply fails once with the new password
	failStore string
	finished  []string
}

func (f *fakeDB) Managed() bool                                       { return true }
func (f *fakeDB) Accounts() []string                                  { return []string{"dba_agent", "exporter", "root"} }
func (f *fakeDB) SecretName(a string) string                          { return "mysql." + a }
func (f *fakeDB) Current(_ context.Context, a string) (string, error) { return f.file[a], nil }
func (f *fakeDB) Check(_ context.Context, a, pw string) error {
	if f.db[a] != pw {
		return errors.New("access denied")
	}
	return nil
}
func (f *fakeDB) Apply(_ context.Context, a, old, pw string) error {
	if f.failApply == a {
		f.failApply = ""
		return fmt.Errorf("server said no to %s", pw) // must be redacted
	}
	f.db[a] = pw
	return nil
}
func (f *fakeDB) Store(_ context.Context, a, pw string) (func(context.Context) error, error) {
	if _, ok := f.file[a]; !ok { // root has no file
		return func(context.Context) error { return nil }, nil
	}
	prev := f.file[a]
	undo := func(context.Context) error { f.file[a] = prev; return nil }
	if f.failStore == a {
		return undo, errors.New("disk full")
	}
	f.file[a] = pw
	return undo, nil
}
func (f *fakeDB) Finish(_ context.Context, a string) error {
	f.finished = append(f.finished, a)
	return nil
}

func setup() (*fakeEscrow, *fakeDB, Handler) {
	es := &fakeEscrow{vals: map[string][]string{"mysql.dba_agent": {"a1"}, "mysql.exporter": {"e1"}, "mysql.root": {"r1"}}}
	db := &fakeDB{db: map[string]string{"dba_agent": "a1", "exporter": "e1", "root": "r1"},
		file: map[string]string{"dba_agent": "a1", "exporter": "e1"}}
	n := 0
	h := Handler{Engines: map[string]Rotator{"mysql": db}, Escrow: es,
		Password: func() (string, error) { n++; return fmt.Sprintf("new%d", n), nil }}
	return es, db, h
}

func job(p string) api.Job {
	return api.Job{ID: "j1", Type: "credential_rotate", Params: json.RawMessage(p)}
}

func TestRotateAll(t *testing.T) {
	es, db, h := setup()
	if err := h.Precheck(context.Background(), job(`{"engine":"mysql"}`), func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	b, err := h.Run(context.Background(), job(`{"engine":"mysql"}`), func(string, float64) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"dba_agent", "exporter", "root"} {
		if db.db[a] == "" || db.db[a] != es.latest("mysql."+a) {
			t.Errorf("%s: db %q escrow %q", a, db.db[a], es.latest("mysql."+a))
		}
	}
	if db.file["dba_agent"] != db.db["dba_agent"] || db.file["exporter"] != db.db["exporter"] {
		t.Errorf("files %v db %v", db.file, db.db)
	}
	if strings.Contains(string(b), "new") {
		t.Fatalf("result holds a password: %s", b)
	}
	var r Result
	_ = json.Unmarshal(b, &r)
	if len(r.Accounts) != 3 || r.Accounts[0].From != 1 || r.Accounts[0].To != 2 || len(db.finished) != 3 {
		t.Fatalf("%+v finished %v", r, db.finished)
	}
}

func TestApplyFailsEscrowsOldAgain(t *testing.T) {
	es, db, h := setup()
	db.failApply = "exporter"
	b, err := h.Run(context.Background(), job(`{"engine":"mysql","accounts":["exporter"]}`), func(string, float64) {})
	if err == nil || strings.Contains(err.Error(), "new1") {
		t.Fatalf("err %v", err)
	}
	if db.db["exporter"] != "e1" || es.latest("mysql.exporter") != "e1" || len(es.vals["mysql.exporter"]) != 3 {
		t.Fatalf("db %q escrow %v", db.db["exporter"], es.vals["mysql.exporter"])
	}
	var r Result
	_ = json.Unmarshal(b, &r)
	if r.Accounts[0].OK || r.Accounts[0].To != 3 {
		t.Fatalf("%+v", r)
	}
}

func TestStoreFailsPutsOldBack(t *testing.T) {
	es, db, h := setup()
	db.failStore = "dba_agent"
	_, err := h.Run(context.Background(), job(`{"engine":"mysql","accounts":["dba_agent","exporter"]}`), func(string, float64) {})
	if err == nil {
		t.Fatal("want error")
	}
	if db.db["dba_agent"] != "a1" || db.file["dba_agent"] != "a1" || es.latest("mysql.dba_agent") != "a1" {
		t.Fatalf("db %v file %v escrow %v", db.db, db.file, es.vals)
	}
	// the next account still rotates
	if db.db["exporter"] == "e1" || db.db["exporter"] != es.latest("mysql.exporter") {
		t.Fatalf("exporter %q escrow %v", db.db["exporter"], es.vals["mysql.exporter"])
	}
}

func TestEscrowDownChangesNothing(t *testing.T) {
	es, db, h := setup()
	es.fail = true
	if _, err := h.Run(context.Background(), job(`{"engine":"mysql","accounts":["root"]}`), func(string, float64) {}); err == nil {
		t.Fatal("want error")
	}
	if db.db["root"] != "r1" {
		t.Fatal("database changed without escrow")
	}
}

func TestResume(t *testing.T) {
	es, db, h := setup()
	// the last process escrowed version 2 and changed the database, then died
	es.vals["mysql.dba_agent"] = append(es.vals["mysql.dba_agent"], "n2")
	db.db["dba_agent"] = "n2"
	st, _ := json.Marshal(state{Account: "dba_agent", Old: 1, New: 2})
	if _, err := h.Resume(context.Background(), job(`{"engine":"mysql","accounts":["dba_agent"]}`), st, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	if db.file["dba_agent"] != "n2" {
		t.Fatalf("file %q", db.file["dba_agent"])
	}
	// it died before the database change: the change is made now
	es, db, h = setup()
	es.vals["mysql.dba_agent"] = append(es.vals["mysql.dba_agent"], "n2")
	if _, err := h.Resume(context.Background(), job(`{"engine":"mysql","accounts":["dba_agent"]}`), st, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	if db.db["dba_agent"] != "n2" || db.file["dba_agent"] != "n2" {
		t.Fatalf("db %v file %v", db.db, db.file)
	}
}

func TestBadAccount(t *testing.T) {
	_, _, h := setup()
	if err := h.Precheck(context.Background(), job(`{"engine":"mysql","accounts":["app"]}`), func(string, float64) {}); err == nil {
		t.Fatal("want error")
	}
	if err := h.Precheck(context.Background(), job(`{"engine":"oracle"}`), func(string, float64) {}); err == nil {
		t.Fatal("want error")
	}
}

func TestNewPassword(t *testing.T) {
	a, _ := NewPassword()
	b, _ := NewPassword()
	if len(a) != 32 || a == b {
		t.Fatal(a, b)
	}
}
