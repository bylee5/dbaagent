package mongodb

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/bylee5/dbaagent/internal/api"
)

// rsStatus is the part of replSetGetStatus the inventory reports.
type rsStatus struct {
	Set     string `bson:"set"`
	Members []struct {
		Name       string    `bson:"name"`
		Health     float64   `bson:"health"`
		StateStr   string    `bson:"stateStr"`
		Self       bool      `bson:"self"`
		OptimeDate time.Time `bson:"optimeDate"`
	} `bson:"members"`
}

// Replication reads the replica set for the inventory (docs/ha.md 3). Nil when it cannot
// connect or the server runs without a replica set.
func (e *Engine) Replication(ctx context.Context) *api.Replication {
	cl, _, err := e.admin()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var st rsStatus
	if err := run(ctx, cl, "admin", bson.D{{Key: "replSetGetStatus", Value: 1}}, &st); err != nil {
		return nil
	}
	return replicationOf(st)
}

func replicationOf(st rsStatus) *api.Replication {
	r := &api.Replication{Role: api.RoleStandalone, SetName: st.Set, LagSeconds: -1}
	var primary time.Time
	for _, m := range st.Members {
		if m.StateStr == "PRIMARY" {
			primary = m.OptimeDate
		}
	}
	for _, m := range st.Members {
		lag := int64(-1)
		if !primary.IsZero() && !m.OptimeDate.IsZero() && (m.StateStr == "SECONDARY" || m.StateStr == "PRIMARY") {
			lag = max(int64(primary.Sub(m.OptimeDate)/time.Second), 0)
			if m.StateStr == "SECONDARY" && lag > r.LagSeconds {
				r.LagSeconds = lag
			}
		}
		r.Members = append(r.Members, api.ReplMember{Name: m.Name, State: m.StateStr, Healthy: m.Health == 1, Self: m.Self, LagSeconds: lag})
		if m.Self && len(st.Members) > 1 {
			switch m.StateStr {
			case "PRIMARY":
				r.Role = api.RolePrimary
			case "SECONDARY":
				r.Role = api.RoleReplica
			default:
				r.Role = api.RoleOther
			}
		}
	}
	if len(st.Members) <= 1 {
		r.Members = nil // the usual one-member set (DESIGN D7): nothing to show
		if len(st.Members) == 1 && (st.Members[0].StateStr != "PRIMARY" || st.Members[0].Health != 1) {
			r.Role = api.RoleOther
		}
	}
	return r
}
