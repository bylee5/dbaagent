package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// configByEngine runs config_apply with the handler of the job's engine (docs/config-apply.md).
type configByEngine map[string]jobrunner.Handler

func (c configByEngine) pick(j api.Job) (jobrunner.Handler, error) {
	var p api.ConfigApplyParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	h, ok := c[p.Engine]
	if !ok {
		return nil, fmt.Errorf("config_apply: engine %q is not supported on this agent", p.Engine)
	}
	return h, nil
}

func (c configByEngine) Precheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	h, err := c.pick(j)
	if err != nil {
		return err
	}
	return h.Precheck(ctx, j, p)
}

func (c configByEngine) Run(ctx context.Context, j api.Job, p jobrunner.Progress) (json.RawMessage, error) {
	h, err := c.pick(j)
	if err != nil {
		return nil, err
	}
	return h.Run(ctx, j, p)
}

func (c configByEngine) Postcheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	h, err := c.pick(j)
	if err != nil {
		return err
	}
	return h.Postcheck(ctx, j, p)
}
