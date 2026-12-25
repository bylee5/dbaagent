package api

import (
	"strings"
	"testing"
)

func TestReplicationProblem(t *testing.T) {
	for _, c := range []struct {
		name string
		r    *Replication
		want string // part of Problem; "" none
		sum  string
	}{
		{"nil", nil, "", ""},
		{"standalone", &Replication{Role: RoleStandalone, LagSeconds: -1}, "", ""},
		{"replica ok", &Replication{Role: RoleReplica, Source: "db1:3306", IO: "Yes", SQL: "Yes", LagSeconds: 3}, "", "replica ← db1:3306"},
		{"replica stopped", &Replication{Role: RoleReplica, Source: "db1:3306", IO: "Connecting", SQL: "Yes", Error: "error connecting"},
			"stopped: IO Connecting: error connecting", "replica ← db1:3306"},
		{"replica sql", &Replication{Role: RoleReplica, Source: "db1:3306", IO: "Yes", SQL: "No"}, "SQL No", ""},
		{"backup pause", &Replication{Role: RoleReplica, Source: "db1:3306", IO: "Yes", SQL: "No", Paused: "backup b1"}, "", ""},
		{"pause, io down", &Replication{Role: RoleReplica, Source: "db1:3306", IO: "No", SQL: "No", Paused: "backup b1"}, "IO No, SQL No", ""},
		{"primary", &Replication{Role: RolePrimary, Replicas: []string{"db2:3306", "db3:3306"}}, "", "primary · replica 2"},
		{"rs ok", &Replication{Role: RoleReplica, SetName: "rs0", Members: []ReplMember{
			{Name: "a:27017", State: "PRIMARY", Healthy: true}, {Name: "b:27017", State: "SECONDARY", Healthy: true, Self: true}}}, "", "rs0 2멤버 (SECONDARY)"},
		{"rs down", &Replication{SetName: "rs0", Members: []ReplMember{
			{Name: "a:27017", State: "PRIMARY", Healthy: true}, {Name: "b:27017", State: "(not reachable/healthy)"}}}, "b:27017 (not reachable/healthy)", ""},
		{"rs no primary", &Replication{SetName: "rs0", Members: []ReplMember{
			{Name: "a:27017", State: "SECONDARY", Healthy: true}, {Name: "b:27017", State: "SECONDARY", Healthy: true}}}, "no PRIMARY", ""},
	} {
		p := c.r.Problem()
		if (c.want == "") != (p == "") || !strings.Contains(p, c.want) {
			t.Errorf("%s: Problem %q, want %q", c.name, p, c.want)
		}
		if c.sum != "" && c.r.Summary() != c.sum {
			t.Errorf("%s: Summary %q, want %q", c.name, c.r.Summary(), c.sum)
		}
	}
	if _, ok := (&Replication{LagSeconds: ReplLagWarn, Paused: "backup b1"}).Lagging(); ok {
		t.Error("catching up after a backup is lagging")
	}
	if _, ok := (&Replication{LagSeconds: ReplLagWarn - 1}).Lagging(); ok {
		t.Error("lag under the limit is lagging")
	}
	if l, ok := (&Replication{LagSeconds: ReplLagWarn}).Lagging(); !ok || l != ReplLagWarn {
		t.Error("lag at the limit is not lagging")
	}
}
