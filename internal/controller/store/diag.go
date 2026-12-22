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

// DiagStore keeps diag policies, the captures agents report and their bundles (docs/diag.md 7.1).
type DiagStore interface {
	// PutDiagPolicy inserts or replaces the policy of (env, hostname, engine).
	PutDiagPolicy(ctx context.Context, p api.DiagPolicy) error
	GetDiagPolicy(ctx context.Context, env api.Env, hostname, engine string) (api.DiagPolicy, error)
	// ListDiagPolicies lists the stored policies by env, hostname and engine.
	ListDiagPolicies(ctx context.Context) ([]api.DiagPolicy, error)

	// CreateDiagCapture records a capture and, with data, its bundle in one transaction.
	// d.Data is not stored in the record. ErrConflict if the ID is taken.
	CreateDiagCapture(ctx context.Context, d api.DiagCapture, data []byte) error
	// GetDiagCapture is the record, without the bundle.
	GetDiagCapture(ctx context.Context, id string) (api.DiagCapture, error)
	// ListDiagCaptures lists records without bundles.
	ListDiagCaptures(ctx context.Context, f DiagFilter) ([]api.DiagCapture, error)
	// GetDiagBlob is the bundle; ErrNotFound if it was deleted or never stored.
	GetDiagBlob(ctx context.Context, id string) ([]byte, error)
	// DeleteDiagBlob removes the bundle and marks the record deleted with message; ErrNotFound
	// for an unknown ID, ErrConflict if it has no bundle (deleted already, or failed).
	DeleteDiagBlob(ctx context.Context, id, message string, at time.Time) error
	// DeleteDiagCapture removes the record and any bundle (retention of failed and deleted
	// records); unknown IDs are ignored.
	DeleteDiagCapture(ctx context.Context, id string) error
	// DiagBlobBytes is the size of every stored bundle.
	DiagBlobBytes(ctx context.Context) (int64, error)
}
