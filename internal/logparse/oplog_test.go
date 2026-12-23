package logparse

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func readOplog(t *testing.T, s *OplogSummary, name string) ([]*ChangeRow, OplogPos) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "oplog", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []Row
	var last OplogPos
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var d bson.D
		if err := bson.UnmarshalExtJSON(sc.Bytes(), true, &d); err != nil {
			t.Fatal(err)
		}
		raw, _ := bson.Marshal(d)
		rows, pos, err := s.Add(raw)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
		last = pos
	}
	out = append(out, s.CloseMinutes(time.Now().Add(time.Hour), true)...)
	return changeRows(out), last
}

func TestOplogSummary(t *testing.T) {
	s := &OplogSummary{Env: "dev", Host: "db-dev-01", Source: "mongod_oplog", Managed: true}
	rows, last := readOplog(t, s, "mongo80.jsonl")
	if last.IsZero() {
		t.Fatal("no position")
	}
	sum := map[string]uint64{}
	cats := map[string]int{}
	ids := map[uint64]bool{}
	for _, r := range rows {
		if ids[r.RowID] {
			t.Errorf("duplicate row id %+v", r)
		}
		ids[r.RowID] = true
		if strings.Contains(r.Statement, "SCRAM") || strings.Contains(r.Statement, "credentials") || strings.Contains(r.Statement, "storedKey") {
			t.Errorf("credentials left in %q", r.Statement)
		}
		switch r.Kind {
		case ChangeSummary:
			sum[r.DB+"."+r.Object+" "+r.Op] += r.Rows
		case ChangeSecurity:
			cats[r.Category]++
			t.Logf("security %s %s.%s %s session=%q %q", r.Category, r.DB, r.Object, r.Op, r.Session, r.Statement)
		case ChangeDDL:
			t.Logf("ddl %s.%s %s", r.DB, r.Object, r.Op)
		}
	}
	for k, n := range map[string]uint64{"shop.orders insert": 3, "shop.orders update": 2, "shop.orders delete": 1, "shop.txn insert": 50} {
		if sum[k] != n {
			t.Errorf("summary %s = %d, want %d (all %v)", k, sum[k], n, sum)
		}
	}
	// createUser, updateUser, grantRoles, createRole, dropUser | rename, drop x3, dropDatabase
	if cats[CatUserAdmin] != 5 || cats[CatDestroy] != 5 {
		t.Errorf("security categories %v", cats)
	}
	var grant string
	for _, r := range rows {
		if r.Category == CatUserAdmin && strings.Contains(r.Statement, "roles") && strings.Contains(r.Statement, "root@admin") {
			grant = r.Statement
		}
	}
	if grant == "" {
		t.Error("grantRolesToUser does not show the roles")
	}
	// again: the same row ids
	s2 := &OplogSummary{Env: "dev", Host: "db-dev-01", Source: "mongod_oplog", Managed: true}
	again, _ := readOplog(t, s2, "mongo80.jsonl")
	for _, r := range again {
		if !ids[r.RowID] {
			t.Errorf("row id changed: %+v", r)
		}
	}
}
