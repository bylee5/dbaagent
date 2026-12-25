package credrotate

import (
	"context"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// lostDB is fakeDB whose local files can be gone: gone[a] makes Current fail with
// fs.ErrNotExist; noPkg[a] makes Store fail the same way (an exporter not installed).
type lostDB struct {
	*fakeDB
	gone, noPkg map[string]bool
}

func (l lostDB) Current(ctx context.Context, a string) (string, error) {
	if l.gone[a] || l.noPkg[a] {
		return "", fs.ErrNotExist
	}
	return l.fakeDB.Current(ctx, a)
}

func (l lostDB) Store(ctx context.Context, a, pw string) (func(context.Context) error, error) {
	if l.noPkg[a] {
		return nil, &fs.PathError{Op: "open", Path: "/etc/exporter", Err: fs.ErrNotExist}
	}
	if l.gone[a] {
		l.file[a] = "" // the file is made again
		delete(l.gone, a)
	}
	return l.fakeDB.Store(ctx, a, pw)
}

func restoreJob(p string) api.Job {
	return api.Job{ID: "j2", Type: "secret_restore", Params: json.RawMessage(p)}
}

func runRestore(t *testing.T, h Restore, p string) (RestoreResult, error) {
	t.Helper()
	b, err := h.Run(context.Background(), restoreJob(p), func(string, float64) {})
	var r RestoreResult
	if jerr := json.Unmarshal(b, &r); jerr != nil {
		t.Fatalf("result %s: %v", b, jerr)
	}
	return r, err
}

func states(r RestoreResult) string {
	var s []string
	for _, a := range r.Accounts {
		s = append(s, a.Account+"="+a.State)
	}
	return strings.Join(s, " ")
}

func TestRestoreLostFile(t *testing.T) {
	es, db, _ := setup()
	l := lostDB{fakeDB: db, gone: map[string]bool{"dba_agent": true}, noPkg: map[string]bool{}}
	delete(db.file, "dba_agent")
	db.file["exporter"] = "stale" // overwritten by hand
	h := Restore{Engines: map[string]Rotator{"mysql": l}, Escrow: es}
	if err := h.Precheck(context.Background(), restoreJob(`{"engine":"mysql"}`), func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	r, err := runRestore(t, h, `{"engine":"mysql"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := states(r); got != "dba_agent=restored exporter=restored root=skipped" {
		t.Fatalf("states %s", got)
	}
	if db.file["dba_agent"] != "a1" || db.file["exporter"] != "e1" {
		t.Fatalf("files %v", db.file)
	}
	if len(es.vals["mysql.dba_agent"]) != 1 || db.db["dba_agent"] != "a1" {
		t.Fatal("restore changed the escrow or the database")
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "a1") || strings.Contains(string(b), "e1") {
		t.Fatalf("result holds a password: %s", b)
	}
	// again: nothing to do
	if r, err = runRestore(t, h, `{"engine":"mysql"}`); err != nil || states(r) != "dba_agent=same exporter=same root=skipped" {
		t.Fatalf("second run %s %v", states(r), err)
	}
}

func TestRestoreEscrowWrong(t *testing.T) {
	es, db, _ := setup()
	db.db["exporter"] = "changed-by-hand" // the escrow no longer matches the database
	db.file["exporter"] = "lost"
	h := Restore{Engines: map[string]Rotator{"mysql": lostDB{fakeDB: db, gone: map[string]bool{}, noPkg: map[string]bool{}}}, Escrow: es}
	r, err := runRestore(t, h, `{"engine":"mysql","accounts":["exporter"]}`)
	if err == nil || !strings.Contains(err.Error(), "credential_reset") {
		t.Fatalf("want a pointer to credential_reset, got %v", err)
	}
	if states(r) != "exporter=failed" || db.file["exporter"] != "lost" {
		t.Fatalf("%s file %q", states(r), db.file["exporter"])
	}
	if strings.Contains(err.Error(), "changed-by-hand") || strings.Contains(err.Error(), "e1") {
		t.Fatalf("error holds a password: %v", err)
	}
}

func TestRestoreSkipsMissingPackageAndUndoes(t *testing.T) {
	es, db, _ := setup()
	db.file["dba_agent"] = "old"
	db.failStore = "dba_agent"
	l := lostDB{fakeDB: db, gone: map[string]bool{}, noPkg: map[string]bool{"exporter": true}}
	h := Restore{Engines: map[string]Rotator{"mysql": l}, Escrow: es}
	r, err := runRestore(t, h, `{"engine":"mysql"}`)
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err %v", err)
	}
	if got := states(r); got != "dba_agent=failed exporter=skipped root=skipped" {
		t.Fatalf("states %s", got)
	}
	if db.file["dba_agent"] != "old" {
		t.Fatalf("file not put back: %q", db.file["dba_agent"])
	}
}

func TestRestoreNoEscrow(t *testing.T) {
	_, db, _ := setup()
	es := &fakeEscrow{vals: map[string][]string{}}
	h := Restore{Engines: map[string]Rotator{"mysql": db}, Escrow: es}
	err := h.Precheck(context.Background(), restoreJob(`{"engine":"mysql"}`), func(string, float64) {})
	if err == nil || !strings.Contains(err.Error(), "credential_reset") {
		t.Fatalf("err %v", err)
	}
	if _, err := runRestore(t, h, `{"engine":"mysql","accounts":["dba_agent"]}`); err == nil {
		t.Fatal("want failure without escrow")
	}
}
