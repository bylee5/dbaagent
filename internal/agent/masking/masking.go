// Package masking masks the data a restore brought from another env (docs/masking.md 4): the
// restore job runs as usual, then the same job applies the rules the controller copied from
// the mask set into params.mask.
package masking

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

// Masker applies rules to an engine's data. salt is the job's own (random), so a hash is the
// same for the same value within one restore and not across restores.
type Masker interface {
	Mask(ctx context.Context, rules []api.MaskRule, salt string, prog func(string)) ([]api.MaskedColumn, error)
}

// Handler wraps the restore handler.
type Handler struct {
	Restore jobrunner.Handler
	Maskers map[string]Masker
}

func params(j api.Job) (api.RestoreParams, error) {
	var p api.RestoreParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	return p, nil
}

func (h Handler) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := params(j)
	if err != nil {
		return err
	}
	if len(p.Mask) > 0 {
		if err := api.ValidateMaskRules(p.Engine, p.Mask); err != nil {
			return err
		}
		if h.Maskers[p.Engine] == nil {
			return fmt.Errorf("masking is not supported for %s", p.Engine)
		}
	}
	return h.Restore.Precheck(ctx, j, prog)
}

func (h Handler) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	out, err := h.Restore.Run(ctx, j, prog)
	if err != nil {
		return out, err
	}
	p, err := params(j)
	if err != nil || len(p.Mask) == 0 {
		return out, err
	}
	var res api.RestoreResult
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("restored, but its result cannot be read, so the data is NOT masked: %w", err)
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("restored, but the data is NOT masked: %w", err)
	}
	prog(fmt.Sprintf("masking %d column(s) with mask set %s", len(p.Mask), p.MaskSet), -1)
	cols, err := h.Maskers[p.Engine].Mask(ctx, p.Mask, hex.EncodeToString(b), func(s string) { prog(s, -1) })
	if err != nil {
		return nil, fmt.Errorf("restored, but masking failed and the restored data is NOT fully masked: drop it or mask it by hand: %w", err)
	}
	res.Masked = &api.MaskResult{Set: p.MaskSet, Columns: cols}
	return json.Marshal(res)
}

func (h Handler) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	return h.Restore.Postcheck(ctx, j, prog)
}
