package store

import (
	"context"

	"github.com/bylee5/dbaagent/internal/api"
)

// MaskStore keeps the mask sets (docs/masking.md 2).
type MaskStore interface {
	// PutMaskSet inserts or replaces the set of that name.
	PutMaskSet(ctx context.Context, s api.MaskSet) error
	GetMaskSet(ctx context.Context, name string) (api.MaskSet, error)
	// ListMaskSets lists the sets by name.
	ListMaskSets(ctx context.Context) ([]api.MaskSet, error)
	// DeleteMaskSet removes a set; ErrNotFound when there is none.
	DeleteMaskSet(ctx context.Context, name string) error
}
