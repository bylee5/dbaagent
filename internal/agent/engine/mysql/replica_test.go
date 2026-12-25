package mysql

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
)

func TestReplicaServerID(t *testing.T) {
	a, b := ReplicaServerID("db-stg-02"), ReplicaServerID("db-stg-03")
	if a < 2 || b < 2 || a == b || a != ReplicaServerID("db-stg-02") {
		t.Fatalf("server ids %d %d", a, b)
	}
}

// TestReplicaParams: the password opens only with this agent's key and must be letters and
// digits (it goes into SQL as a literal); the source host must be a host name.
func TestReplicaParams(t *testing.T) {
	k, err := jobkey.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, _ := jobkey.Load(t.TempDir())
	seal := func(to *jobkey.Key, pw string) string {
		s, err := jobkey.Seal(to.Recipient(), []byte(pw))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	good := strings.Repeat("Ab3", 10)
	h := ReplicaStart{Key: k}
	for _, tc := range []struct {
		name string
		p    api.ReplicaStartParams
		want string
	}{
		{"ok", api.ReplicaStartParams{Engine: "mysql", SourceHost: "db-stg-01", SourcePort: 3306, Password: seal(k, good)}, ""},
		{"engine", api.ReplicaStartParams{Engine: "mongodb", SourceHost: "db-stg-01", SourcePort: 3306, Password: seal(k, good)}, "for mysql"},
		{"host quote", api.ReplicaStartParams{Engine: "mysql", SourceHost: "db'x", SourcePort: 3306, Password: seal(k, good)}, "not a host name"},
		{"port", api.ReplicaStartParams{Engine: "mysql", SourceHost: "db-stg-01", Password: seal(k, good)}, "source_port"},
		{"other key", api.ReplicaStartParams{Engine: "mysql", SourceHost: "db-stg-01", SourcePort: 3306, Password: seal(other, good)}, "replication password"},
		{"quote in password", api.ReplicaStartParams{Engine: "mysql", SourceHost: "db-stg-01", SourcePort: 3306, Password: seal(k, good+"'")}, "letters and digits"},
		{"short", api.ReplicaStartParams{Engine: "mysql", SourceHost: "db-stg-01", SourcePort: 3306, Password: seal(k, "abc")}, "letters and digits"},
	} {
		raw, _ := json.Marshal(tc.p)
		_, pw, err := h.parse(api.Job{Params: raw})
		switch {
		case tc.want == "" && (err != nil || pw != good):
			t.Errorf("%s: %q %v", tc.name, pw, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	raw, _ := json.Marshal(api.ReplAccountParams{Engine: "mysql", Replica: "db-stg-02", Password: seal(k, good)})
	if _, pw, err := (ReplAccount{Key: k}).parse(api.Job{Params: raw}); err != nil || pw != good {
		t.Errorf("repl_account: %q %v", pw, err)
	}
	if _, _, err := (ReplAccount{}).parse(api.Job{Params: raw}); err == nil {
		t.Error("no job key: no error")
	}
}

func TestSwitchoverParams(t *testing.T) {
	k, _ := jobkey.Load(t.TempDir())
	sealed, _ := jobkey.Seal(k.Recipient(), []byte(strings.Repeat("Ab3", 10)))
	for _, tc := range []struct {
		p    api.SwitchoverParams
		want string
	}{
		{api.SwitchoverParams{Engine: "mysql", Peer: "db-stg-02:3306", Password: sealed}, ""},
		{api.SwitchoverParams{Engine: "mysql", Peer: "db-stg-02", Password: sealed}, "host:port"},
		{api.SwitchoverParams{Engine: "mysql", Peer: "x';--:3306", Password: sealed}, "host:port"},
		{api.SwitchoverParams{Engine: "mongodb", Peer: "db-stg-02:3306", Password: sealed}, "for mysql"},
	} {
		raw, _ := json.Marshal(tc.p)
		p, _, err := parseSwitchover(api.Job{Params: raw}, k, "switchover_demote")
		switch {
		case tc.want == "" && (err != nil || p.WaitSeconds != 60):
			t.Errorf("%+v: %v", tc.p, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%+v: %v, want %q", tc.p, err, tc.want)
		}
	}
}

// TestPausedFor: the inventory reports the backup pause until the replica caught up, and not
// after the SQL thread stopped for another reason.
func TestPausedFor(t *testing.T) {
	defer paused.Store(nil)
	paused.Store(&replPause{reason: "backup b1"})
	r := &api.Replication{Role: api.RoleReplica, IO: "Yes", SQL: "No", LagSeconds: -1}
	if pausedFor(r); r.Paused != "backup b1" {
		t.Fatalf("paused: %+v", r)
	}
	paused.Store(&replPause{reason: "backup b1", resumed: true})
	r = &api.Replication{Role: api.RoleReplica, IO: "Yes", SQL: "Yes", LagSeconds: 4000}
	if pausedFor(r); r.Paused == "" {
		t.Fatal("catching up: still paused")
	}
	r = &api.Replication{Role: api.RoleReplica, IO: "Yes", SQL: "Yes", LagSeconds: 3}
	if pausedFor(r); r.Paused != "" || paused.Load() != nil {
		t.Fatalf("caught up: %+v", r)
	}
	paused.Store(&replPause{reason: "backup b2", resumed: true})
	r = &api.Replication{Role: api.RoleReplica, IO: "Yes", SQL: "No", LagSeconds: -1}
	if pausedFor(r); r.Paused != "" || paused.Load() != nil {
		t.Fatalf("stopped again: %+v", r)
	}
}
