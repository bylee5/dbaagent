package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// byEngine is one job type whose handler depends on the params' engine (replication jobs:
// MySQL and PostgreSQL, docs/ha.md 6.4). No engine means MySQL, as before PostgreSQL had them.
type byEngine map[string]jobrunner.Handler

func (b byEngine) pick(j api.Job) (jobrunner.Handler, error) {
	var p struct {
		Engine string `json:"engine"`
	}
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	if p.Engine == "" {
		p.Engine = api.EngineMySQL
	}
	h, ok := b[p.Engine]
	if !ok {
		return nil, fmt.Errorf("%s: not for engine %q on this agent", j.Type, p.Engine)
	}
	return h, nil
}

func (b byEngine) Precheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	h, err := b.pick(j)
	if err != nil {
		return err
	}
	return h.Precheck(ctx, j, p)
}

func (b byEngine) Run(ctx context.Context, j api.Job, p jobrunner.Progress) (json.RawMessage, error) {
	h, err := b.pick(j)
	if err != nil {
		return nil, err
	}
	return h.Run(ctx, j, p)
}

func (b byEngine) Postcheck(ctx context.Context, j api.Job, p jobrunner.Progress) error {
	h, err := b.pick(j)
	if err != nil {
		return err
	}
	return h.Postcheck(ctx, j, p)
}
