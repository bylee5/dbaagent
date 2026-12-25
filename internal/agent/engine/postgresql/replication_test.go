package postgresql

import (
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestParseReplication(t *testing.T) {
	if r := parseReplication("f||f|-1|"); r.Role != api.RoleStandalone || r.Problem() != "" || r.Summary() != "" {
		t.Fatalf("standalone %+v", r)
	}
	p := parseReplication("f||f|-1|10.0.0.2;walreceiver;streaming,10.0.0.3;s2;catchup")
	if p.Role != api.RolePrimary || len(p.Replicas) != 2 || p.Summary() != "primary · replica 2" {
		t.Fatalf("primary %+v", p)
	}
	s := parseReplication("t|streaming;db-pg-1;5432|f|3|")
	if s.Role != api.RoleReplica || s.Source != "db-pg-1:5432" || s.LagSeconds != 3 || s.Problem() != "" || !s.ReadOnly {
		t.Fatalf("standby %+v %q", s, s.Problem())
	}
	if b := parseReplication("t||t|900|"); b.Problem() == "" || b.SQL != "No (replay paused)" {
		t.Fatalf("broken standby %+v", b)
	}
	if parseReplication("garbage") != nil {
		t.Fatal("garbage parsed")
	}
}
