package store

import (
	"context"

	"github.com/bylee5/dbaagent/internal/api"
)

// LogStore keeps log policies and the source states agents report (docs/log-collection.md 5.2).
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

	// Remote sources (L2). PutLogSource inserts or replaces by name.
	PutLogSource(ctx context.Context, s api.LogSource) error
	GetLogSource(ctx context.Context, name string) (api.LogSource, error)
	ListLogSources(ctx context.Context) ([]api.LogSource, error)
	DeleteLogSource(ctx context.Context, name string) error

	PutLogHostMap(ctx context.Context, m api.LogHostMap) error
	GetLogHostMap(ctx context.Context, hostname string) (api.LogHostMap, error)
	ListLogHostMap(ctx context.Context) ([]api.LogHostMap, error)
	DeleteLogHostMap(ctx context.Context, hostname string) error

	PutLogCollector(ctx context.Context, c api.LogCollector) error
	ListLogCollectors(ctx context.Context) ([]api.LogCollector, error)
	DeleteLogCollector(ctx context.Context, agentID string) error

	// PutLogCursors stores the positions a collector reported, replacing older ones per source.
	PutLogCursors(ctx context.Context, cs []api.LogCursor) error
	// ListLogCursors lists the positions whose source starts with prefix ("" means all).
	ListLogCursors(ctx context.Context, prefix string) ([]api.LogCursor, error)
	// DeleteLogCursors drops the positions whose source starts with prefix (a deleted source).
	DeleteLogCursors(ctx context.Context, prefix string) error
}
