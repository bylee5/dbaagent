// Package engine routes the engine job types (install, update, backup, restore) to the
// handler of the engine named in the job's params (DESIGN 5.1, 7).
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// ByEngine is a job handler that dispatches on params.engine.
type ByEngine map[string]jobrunner.Handler

func (b ByEngine) handler(j api.Job) (jobrunner.Handler, error) {
	var p struct {
		Engine string `json:"engine"`
	}
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return nil, fmt.Errorf("params: %w", err)
		}
	}
	h, ok := b[p.Engine]
	if !ok {
		names := make([]string, 0, len(b))
		for n := range b {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("params.engine must be one of %s on this host (got %q)", strings.Join(names, ", "), p.Engine)
	}
	return h, nil
}

func (b ByEngine) Precheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	h, err := b.handler(j)
	if err != nil {
		return err
	}
	return h.Precheck(ctx, j, p)
}

func (b ByEngine) Run(ctx context.Context, j api.Job, p jobrunner.Progress) (json.RawMessage, error) {
	h, err := b.handler(j)
	if err != nil {
		return nil, err
	}
	return h.Run(ctx, j, p)
}

func (b ByEngine) Postcheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	h, err := b.handler(j)
	if err != nil {
		return err
	}
	return h.Postcheck(ctx, j, p)
}
