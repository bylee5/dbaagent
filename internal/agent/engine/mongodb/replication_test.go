package mongodb

import (
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestReplicationOf(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	st := rsStatus{Set: "rs0"}
	add := func(name, state string, health float64, self bool, behind time.Duration) {
		st.Members = append(st.Members, struct {
			Name       string    `bson:"name"`
			Health     float64   `bson:"health"`
			StateStr   string    `bson:"stateStr"`
			Self       bool      `bson:"self"`
			OptimeDate time.Time `bson:"optimeDate"`
		}{name, health, state, self, t0.Add(-behind)})
	}
	add("a:27017", "PRIMARY", 1, false, 0)
	add("b:27017", "SECONDARY", 1, true, 12*time.Second)
	add("c:27017", "SECONDARY", 1, false, 400*time.Second)
	r := replicationOf(st)
	if r.Role != api.RoleReplica || r.LagSeconds != 400 || len(r.Members) != 3 || r.Members[1].LagSeconds != 12 || !r.Members[1].Self {
		t.Fatalf("%+v", r)
	}
	if _, ok := r.Lagging(); !ok || r.Problem() != "" {
		t.Fatalf("lagging/problem: %+v %q", r, r.Problem())
	}

	one := rsStatus{Set: "rs0"}
	one.Members = st.Members[:1]
	one.Members[0].Self = true
	if r := replicationOf(one); r.Role != api.RoleStandalone || r.Members != nil || r.Summary() != "" {
		t.Fatalf("one member: %+v", r)
	}
}
