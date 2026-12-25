package credrotate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// resetDB is fakeDB that can set passwords without the old ones.
type resetDB struct {
	*fakeDB
	missing   string // an account the database does not have
	failReset bool
	recovered int
}

func (r *resetDB) Installed(context.Context) bool { return true }
func (r *resetDB) Reset(_ context.Context, pws map[string]string, _ func(string)) (map[string]error, error) {
	if r.failReset {
		return nil, errors.New("mysqld did not start, saw " + pws["dba_agent"])
	}
	per := map[string]error{}
	for a, pw := range pws {
		if a == r.missing {
			per[a] = errors.New("does not exist")
			continue
		}
		r.db[a] = pw
	}
	return per, nil
}
func (r *resetDB) Recover(context.Context) error { r.recovered++; return nil }

func resetJob(p string) api.Job {
	return api.Job{ID: "j3", Type: "credential_reset", Params: json.RawMessage(p)}
}

func newReset() (*fakeEscrow, *resetDB, Reset) {
	es, db, h := setup()
	db.db = map[string]string{"dba_agent": "unknown", "exporter": "unknown", "root": "unknown"} // escrow is wrong
	r := &resetDB{fakeDB: db}
	return es, r, Reset{Engines: map[string]Rotator{"mysql": r}, Escrow: es, Password: h.Password}
}

func TestResetAll(t *testing.T) {
	es, r, h := newReset()
	if err := h.Precheck(context.Background(), resetJob(`{"engine":"mysql"}`), func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	b, err := h.Run(context.Background(), resetJob(`{"engine":"mysql"}`), func(string, float64) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"dba_agent", "exporter", "root"} {
		if r.db[a] != es.latest("mysql."+a) {
			t.Errorf("%s: db %q escrow %q", a, r.db[a], es.latest("mysql."+a))
		}
	}
	if r.file["dba_agent"] != r.db["dba_agent"] || r.file["exporter"] != r.db["exporter"] {
		t.Fatalf("files %v db %v", r.file, r.db)
	}
	if strings.Contains(string(b), "new") {
		t.Fatalf("result holds a password: %s", b)
	}
}

func TestResetMissingAccount(t *testing.T) {
	_, r, h := newReset()
	r.missing = "exporter"
	b, err := h.Run(context.Background(), resetJob(`{"engine":"mysql"}`), func(string, float64) {})
	if err == nil || !strings.Contains(err.Error(), "exporter: does not exist") {
		t.Fatalf("err %v", err)
	}
	var res Result
	_ = json.Unmarshal(b, &res)
	ok := 0
	for _, a := range res.Accounts {
		if a.OK {
			ok++
		}
	}
	if ok != 2 || r.file["exporter"] != "e1" {
		t.Fatalf("%+v file %q", res, r.file["exporter"])
	}
}

func TestResetFailsRedacted(t *testing.T) {
	_, r, h := newReset()
	r.failReset = true
	_, err := h.Run(context.Background(), resetJob(`{"engine":"mysql"}`), func(string, float64) {})
	if err == nil || strings.Contains(err.Error(), "new1") || !strings.Contains(err.Error(), "credential_reset again") {
		t.Fatalf("err %v", err)
	}
	if r.file["dba_agent"] != "a1" {
		t.Fatal("files changed after a failed reset")
	}
}

func TestResetEscrowDownChangesNothing(t *testing.T) {
	es, r, h := newReset()
	es.fail = true
	if _, err := h.Run(context.Background(), resetJob(`{"engine":"mysql"}`), func(string, float64) {}); err == nil {
		t.Fatal("want failure")
	}
	if r.db["dba_agent"] != "unknown" {
		t.Fatal("database changed without escrow")
	}
}

func TestResetResume(t *testing.T) {
	_, r, h := newReset()
	_, err := h.Resume(context.Background(), resetJob(`{"engine":"mysql"}`), json.RawMessage(`{"stage":"db"}`), func(string, float64) {})
	if err == nil || r.recovered != 1 {
		t.Fatalf("err %v recovered %d", err, r.recovered)
	}
	_, err = h.Resume(context.Background(), resetJob(`{"engine":"mysql"}`), json.RawMessage(`{"stage":"files"}`), func(string, float64) {})
	if err == nil || !strings.Contains(err.Error(), "secret_restore") || r.recovered != 1 {
		t.Fatalf("err %v", err)
	}
}

func TestResetUnsupported(t *testing.T) {
	_, db, _ := setup()
	h := Reset{Engines: map[string]Rotator{"mysql": db}, Escrow: &fakeEscrow{vals: map[string][]string{}}}
	if err := h.Precheck(context.Background(), resetJob(`{"engine":"mysql"}`), func(string, float64) {}); err == nil {
		t.Fatal("an engine without Reset was accepted")
	}
}
