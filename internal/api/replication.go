package api

import (
	"fmt"
	"strings"
)

// Replication roles (docs/ha.md 3).
const (
	RoleStandalone = "standalone" // no replication (MongoDB: a one-member replica set)
	RolePrimary    = "primary"    // MySQL: has replicas; MongoDB: PRIMARY of a set with others
	RoleReplica    = "replica"    // MySQL: replicates from a source; MongoDB: SECONDARY
	RoleOther      = "other"      // MongoDB: any other member state (STARTUP2, RECOVERING, …)
)

// ReplLagWarn is the replication lag that raises a warning (docs/ha.md 4).
const ReplLagWarn = 300

// Replication is an instance's replication as the agent read it (docs/ha.md 3): MySQL from
// SHOW REPLICA STATUS and SHOW REPLICAS, MongoDB from replSetGetStatus. Nil when it could not
// be read (the server is down or not managed).
type Replication struct {
	Role string `json:"role"`
	// ReadOnly is super_read_only or read_only (MySQL).
	ReadOnly bool `json:"read_only,omitempty"`
	// Source is the source host:port of a MySQL replica.
	Source string `json:"source,omitempty"`
	// IO and SQL are Replica_IO_Running and Replica_SQL_Running (Yes, No, Connecting).
	IO  string `json:"io,omitempty"`
	SQL string `json:"sql,omitempty"`
	// LagSeconds is Seconds_Behind_Source (MySQL replica) or, for MongoDB, the largest lag of a
	// SECONDARY behind the PRIMARY; -1 when not known.
	LagSeconds int64 `json:"lag_seconds"`
	// Paused is why the agent stopped the SQL thread itself (a DB backup on the replica,
	// docs/ha.md 7.4) until it catches up again: no stop or lag alert meanwhile.
	Paused string `json:"paused,omitempty"`
	// Error is the replica's last IO or SQL error (MySQL).
	Error string `json:"error,omitempty"`
	// Replicas are the hosts replicating from this MySQL server (SHOW REPLICAS).
	Replicas []string `json:"replicas,omitempty"`
	// SetName and Members describe a MongoDB replica set.
	SetName string       `json:"set_name,omitempty"`
	Members []ReplMember `json:"members,omitempty"`
}

// ReplMember is one member of a MongoDB replica set.
type ReplMember struct {
	Name       string `json:"name"` // host:port
	State      string `json:"state"`
	Healthy    bool   `json:"healthy"`
	Self       bool   `json:"self,omitempty"`
	LagSeconds int64  `json:"lag_seconds"` // behind the PRIMARY; -1 not known
}

// Problem says what is wrong with the replication, "" when nothing is. A lag is not a
// problem here (see Lagging).
func (r *Replication) Problem() string {
	if r == nil {
		return ""
	}
	if r.Role == RoleReplica && r.Source != "" {
		var why []string
		if r.IO != "Yes" {
			why = append(why, "IO "+orNone(r.IO))
		}
		if r.SQL != "Yes" && (r.Paused == "" || r.IO != "Yes") {
			why = append(why, "SQL "+orNone(r.SQL))
		}
		if len(why) > 0 {
			s := "replication from " + r.Source + " stopped: " + strings.Join(why, ", ")
			if r.Error != "" {
				s += ": " + r.Error
			}
			return s
		}
	}
	var bad []string
	for _, m := range r.Members {
		if !m.Healthy || (m.State != "PRIMARY" && m.State != "SECONDARY" && m.State != "ARBITER") {
			bad = append(bad, m.Name+" "+m.State)
		}
	}
	if len(bad) > 0 {
		return "replica set " + r.SetName + " member(s) not healthy: " + strings.Join(bad, ", ")
	}
	if len(r.Members) > 1 {
		primary := false
		for _, m := range r.Members {
			primary = primary || m.State == "PRIMARY"
		}
		if !primary {
			return "replica set " + r.SetName + " has no PRIMARY"
		}
	}
	return ""
}

// Lagging reports the lag when it is at or above ReplLagWarn.
func (r *Replication) Lagging() (int64, bool) {
	if r == nil || r.LagSeconds < ReplLagWarn || r.Paused != "" {
		return 0, false
	}
	return r.LagSeconds, true
}

// Summary is a short label for screens: "replica of db1:3306", "primary · 2 replicas",
// "rs0 3 members (SECONDARY)".
func (r *Replication) Summary() string {
	if r == nil {
		return ""
	}
	if r.SetName != "" {
		if len(r.Members) <= 1 {
			return ""
		}
		self := ""
		for _, m := range r.Members {
			if m.Self {
				self = m.State
			}
		}
		return fmt.Sprintf("%s %d멤버 (%s)", r.SetName, len(r.Members), self)
	}
	switch r.Role {
	case RoleReplica:
		return "replica ← " + r.Source
	case RolePrimary:
		return fmt.Sprintf("primary · replica %d", len(r.Replicas))
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
