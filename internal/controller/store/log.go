package store

import (
	"context"

	"github.com/bylee5/dbaagent/internal/api"
)

// LogStore keeps log policies and the source states agents report (docs/log-analysis.md 5.2).
type LogStore interface {
	// PutLogPolicy inserts or replaces the policy of (env, hostname).
	PutLogPolicy(ctx context.Context, p api.LogPolicy) error
	GetLogPolicy(ctx context.Context, env api.Env, hostname string) (api.LogPolicy, error)
	// ListLogPolicies lists the stored policies by env and hostname.
	ListLogPolicies(ctx context.Context) ([]api.LogPolicy, error)

	// PutLogStatus replaces the states agentID reported: sources it no longer reports go.
	PutLogStatus(ctx context.Context, sts []api.LogStatus, agentID string) error
	// ListLogStatus lists states by env, hostname and source; hostname "" means every server.
	ListLogStatus(ctx context.Context, hostname string) ([]api.LogStatus, error)
}
