package store

import (
	"context"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// ConfCopyFilter narrows ListConfCopies. Zero values mean "any".
type ConfCopyFilter struct {
	Hostname string
	Path     string
	SetID    string
	Kind     string
	Local    bool // has a local copy (location local or both)
	Live     bool // not deleted
	Limit    int
	All      bool // no limit (retention): Limit is ignored
}

// ConfSetFilter narrows ListConfSets. Zero values mean "any".
type ConfSetFilter struct {
	Hostname string
	Env      api.Env
	Live     bool // not deleted
	Limit    int
}

// ConfStore keeps conf backup settings, the copies agents reported and manual conf backups
// (docs/conf-backup-redesign.md 5, 6.3, 4.2).
type ConfStore interface {
	// PutConfPolicy inserts or replaces the policy of p.Hostname.
	PutConfPolicy(ctx context.Context, p api.ConfPolicy) error
	GetConfPolicy(ctx context.Context, hostname string) (api.ConfPolicy, error)
	// ListConfPolicies lists the stored policies by env and hostname.
	ListConfPolicies(ctx context.Context) ([]api.ConfPolicy, error)

	// PutConfCopy inserts or replaces the record with the same key.
	PutConfCopy(ctx context.Context, c api.ConfCopy) error
	// ListConfCopies lists records newest first (by detected_at, then key).
	ListConfCopies(ctx context.Context, f ConfCopyFilter) ([]api.ConfCopy, error)
	// GetConfCopy is the record of one copy.
	GetConfCopy(ctx context.Context, key string) (api.ConfCopy, error)
	// MarkConfCopiesDeleted records that the copies' objects were removed; unknown keys are
	// ignored.
	MarkConfCopiesDeleted(ctx context.Context, keys []string, at time.Time) error
	// MarkConfCopiesGone records that the copies' objects at location (s3 or local) were
	// removed: a copy kept at both is then kept at the other one, else it is deleted (and a
	// local copy's own content is dropped). Unknown keys are ignored.
	MarkConfCopiesGone(ctx context.Context, keys []string, location string, at time.Time) error

	// CreateConfSet records a manual conf backup; ErrConflict if the ID is taken.
	CreateConfSet(ctx context.Context, cs api.ConfSet) error
	GetConfSet(ctx context.Context, id string) (api.ConfSet, error)
	// ListConfSets lists manual conf backups newest first.
	ListConfSets(ctx context.Context, f ConfSetFilter) ([]api.ConfSet, error)
	// MarkConfSetDeleted records who deleted it; ErrConflict if it is deleted already.
	MarkConfSetDeleted(ctx context.Context, id, by string, at time.Time) error
}

func limitOf(n int) int {
	if n <= 0 || n > 1000 {
		return 1000
	}
	return n
}
