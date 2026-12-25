//go:build !windows

package logship

import (
	"context"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// eventLogSource reads the Windows event log; elsewhere it only waits.
type eventLogSource struct {
	*shipper
	store    *posStore
	backfill time.Duration
	poll     time.Duration
	retry    time.Duration
}

func (s *eventLogSource) run(ctx context.Context) {
	s.setState(api.LogStateWaiting, "the Windows event log is read on Windows only")
	<-ctx.Done()
}
