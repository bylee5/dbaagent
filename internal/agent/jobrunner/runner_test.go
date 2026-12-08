package jobrunner

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

type recReporter struct {
	mu     sync.Mutex
	events []api.JobEvent
}

func (r *recReporter) Report(_ context.Context, _ string, ev api.JobEvent) (api.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return api.Job{}, nil
}

func (r *recReporter) states() []api.JobState {
	r.mu.Lock()
	defer r.mu.Unlock()
	var s []api.JobState
	for _, e := range r.events {
		if e.State != "" {
			s = append(s, e.State)
		}
	}
	return s
}

// handoff checkpoints and hands off in Run; Resume returns what was checkpointed.
type handoff struct{ resumed *json.RawMessage }

func (handoff) Precheck(context.Context, api.Job, Progress) error  { return nil }
func (handoff) Postcheck(context.Context, api.Job, Progress) error { return nil }
func (handoff) Run(ctx context.Context, _ api.Job, _ Progress) (json.RawMessage, error) {
	if err := Checkpoint(ctx, map[string]string{"to": "2"}); err != nil {
		return nil, err
	}
	return nil, ErrHandoff
}
func (h handoff) Resume(_ context.Context, _ api.Job, state json.RawMessage, _ Progress) (json.RawMessage, error) {
	*h.resumed = state
	return json.RawMessage(`{"ok":true}`), nil
}

func TestHandoffAndResume(t *testing.T) {
	db := filepath.Join(t.TempDir(), "state.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var resumed json.RawMessage
	j := api.Job{ID: "j-1", Type: "x", Params: json.RawMessage(`{"a":1}`)}

	rep1 := &recReporter{}
	r1, err := New(rep1, db, log)
	if err != nil {
		t.Fatal(err)
	}
	r1.Register("x", handoff{&resumed})
	r1.Execute(context.Background(), j)
	r1.Close()
	if got := rep1.states(); len(got) != 2 || got[1] != api.JobRunning {
		t.Fatalf("first process reported %v; want PRECHECK RUNNING and nothing after the handoff", got)
	}

	rep2 := &recReporter{}
	r2, err := New(rep2, db, log)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	r2.Register("x", handoff{&resumed})
	r2.Recover(context.Background())
	if string(resumed) != `{"to":"2"}` {
		t.Fatalf("resume state: %s", resumed)
	}
	got := rep2.states()
	if len(got) != 2 || got[0] != api.JobPostcheck || got[1] != api.JobSucceeded {
		t.Fatalf("second process reported %v", got)
	}
	// the record is gone: a third start reports nothing
	rep3 := &recReporter{}
	r2.rep = rep3
	r2.Recover(context.Background())
	if len(rep3.events) != 0 {
		t.Fatalf("job recovered twice: %v", rep3.events)
	}
}

func TestRecoverWithoutHandoffFails(t *testing.T) {
	db := filepath.Join(t.TempDir(), "state.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := New(&recReporter{}, db, log)
	if err != nil {
		t.Fatal(err)
	}
	r.save(record{ID: "j-2", Type: "noop", Phase: api.JobRunning})
	rep := &recReporter{}
	r.rep = rep
	r.Register("noop", Noop{})
	r.Recover(context.Background())
	r.Close()
	if got := rep.states(); len(got) != 1 || got[0] != api.JobFailed {
		t.Fatalf("got %v", got)
	}
}
