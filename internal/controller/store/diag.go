package store

import (
	"context"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// DiagFilter narrows ListDiagCaptures. Zero values mean "any".
type DiagFilter struct {
	Env      api.Env
	Hostname string
	Engine   string
	Trigger  string
	Status   string
	Since    time.Time // started at or after
	Until    time.Time // started before
	Oldest   bool      // oldest first (retention, the total limit); else newest first
	Limit    int       // default and maximum 1000
}

// DiagStore keeps diag policies (docs/diag.md 7.1). Captures, bundles and their rows are in
// ClickHouse since D6 (v2.0); DiagFilter narrows the server's list of them.
type DiagStore interface {
	// PutDiagPolicy inserts or replaces the policy of (env, hostname, engine).
	PutDiagPolicy(ctx context.Context, p api.DiagPolicy) error
	GetDiagPolicy(ctx context.Context, env api.Env, hostname, engine string) (api.DiagPolicy, error)
	// ListDiagPolicies lists the stored policies by env, hostname and engine.
	ListDiagPolicies(ctx context.Context) ([]api.DiagPolicy, error)
}
