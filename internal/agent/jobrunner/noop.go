package jobrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Noop is a test job: it sleeps, reports progress, and optionally fails.
// params: {"sleep": "3s", "fail": "precheck|run|postcheck"}
type Noop struct{}

type noopParams struct {
	Sleep string `json:"sleep"`
	Fail  string `json:"fail"`
}

func parseNoop(j api.Job) (noopParams, time.Duration, error) {
	var p noopParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, 0, fmt.Errorf("params: %w", err)
		}
	}
	d := time.Duration(0)
	if p.Sleep != "" {
		var err error
		if d, err = time.ParseDuration(p.Sleep); err != nil {
			return p, 0, fmt.Errorf("params.sleep: %w", err)
		}
	}
	return p, d, nil
}

func (Noop) Precheck(_ context.Context, j api.Job, _ Progress) error {
	p, _, err := parseNoop(j)
	if err != nil {
		return err
	}
	if p.Fail == "precheck" {
		return errors.New("requested failure")
	}
	return nil
}

func (Noop) Run(ctx context.Context, j api.Job, prog Progress) (json.RawMessage, error) {
	p, d, err := parseNoop(j)
	if err != nil {
		return nil, err
	}
	const steps = 4
	for i := 1; i <= steps; i++ {
		select {
		case <-time.After(d / steps):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		prog(fmt.Sprintf("step %d/%d", i, steps), float64(i)/steps)
	}
	if p.Fail == "run" {
		return nil, errors.New("requested failure")
	}
	return json.RawMessage(fmt.Sprintf(`{"slept":%q}`, d)), nil
}

func (Noop) Postcheck(_ context.Context, j api.Job, _ Progress) error {
	p, _, _ := parseNoop(j)
	if p.Fail == "postcheck" {
		return errors.New("requested failure")
	}
	return nil
}
