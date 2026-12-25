// Package jobrunner drives one job through PRECHECK → RUNNING → POSTCHECK → SUCCEEDED/FAILED
// and remembers in-flight jobs on disk so a restarted agent can report them (DESIGN 5.2).
package jobrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
)

// Progress reports intermediate progress (frac in 0..1, or <0 if unknown).
type Progress func(msg string, frac float64)

// Handler implements one job type. Precheck must not change anything.
type Handler interface {
	Precheck(ctx context.Context, j api.Job, p Progress) error
	Run(ctx context.Context, j api.Job, p Progress) (json.RawMessage, error)
	Postcheck(ctx context.Context, j api.Job, p Progress) error
}

// Resumer is a handler whose job survives an agent restart in RUNNING: agent_update replaces
// the agent itself. Run saves its state with Checkpoint and returns ErrHandoff when the process
// is about to be replaced; the next agent calls Resume with that state.
type Resumer interface {
	Handler
	Resume(ctx context.Context, j api.Job, state json.RawMessage, p Progress) (json.RawMessage, error)
}

// ErrHandoff tells the runner that the job continues in the next agent process: the record is
// kept and nothing is reported.
var ErrHandoff = errors.New("job continues after the agent restarts")

type checkpointKey struct{}

type checkpointer struct {
	r   *Runner
	job api.Job
}

type saveKey struct{}

// WithCheckpoint returns a context in which Checkpoint hands the state to save: for a
// handler's tests, which run it outside a Runner.
func WithCheckpoint(ctx context.Context, save func(json.RawMessage) error) context.Context {
	return context.WithValue(ctx, saveKey{}, save)
}

// Checkpoint saves v as the resumable state of the job running in ctx.
func Checkpoint(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if save, ok := ctx.Value(saveKey{}).(func(json.RawMessage) error); ok {
		return save(b)
	}
	cp, ok := ctx.Value(checkpointKey{}).(checkpointer)
	if !ok {
		return errors.New("checkpoint outside a job")
	}
	return cp.r.saveErr(record{ID: cp.job.ID, Type: cp.job.Type, Phase: api.JobRunning, StartedAt: time.Now(), Job: &cp.job, State: b})
}

// Reporter sends job events to the controller (implemented by *client.Client).
type Reporter interface {
	Report(ctx context.Context, jobID string, ev api.JobEvent) (api.Job, error)
}

var bucket = []byte("jobs")

type record struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Phase     api.JobState    `json:"phase"`
	StartedAt time.Time       `json:"started_at"`
	Job       *api.Job        `json:"job,omitempty"`   // kept for resumable jobs
	State     json.RawMessage `json:"state,omitempty"` // Checkpoint data
}

// Runner executes jobs one at a time.
type Runner struct {
	rep      Reporter
	db       *bolt.DB
	log      *slog.Logger
	handlers map[string]Handler

	mu      sync.Mutex
	running map[string]context.CancelFunc

	// OnDone is called after a job's final state was reported (metrics, inventory refresh).
	OnDone func(jobType string, state api.JobState)
	// Around is called before a job's Run; the func it returns, when not nil, right after it
	// (the conf backup attributes the changes found meanwhile to the job, DESIGN 8.2).
	Around func(ctx context.Context, j api.Job) func()
}

func (r *Runner) done(jobType string, state api.JobState) {
	if r.OnDone != nil {
		r.OnDone(jobType, state)
	}
}

// New opens (or creates) the state database at dbPath.
func New(rep Reporter, dbPath string, log *slog.Logger) (*Runner, error) {
	db, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("state db %s: %w", dbPath, err)
	}
	if err := db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucketIfNotExists(bucket); return err }); err != nil {
		db.Close()
		return nil, err
	}
	return &Runner{rep: rep, db: db, log: log, handlers: map[string]Handler{}, running: map[string]context.CancelFunc{}}, nil
}

// Close closes the state database.
func (r *Runner) Close() error { return r.db.Close() }

// Register adds a handler for a job type.
func (r *Runner) Register(jobType string, h Handler) { r.handlers[jobType] = h }

// Running returns the IDs of jobs in progress (sent with heartbeats).
func (r *Runner) Running() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.running))
	for id := range r.running {
		ids = append(ids, id)
	}
	return ids
}

// Recover finishes the jobs a previous agent process left behind: a job that checkpointed
// for a handoff is resumed, every other one is reported FAILED (DESIGN 5.2).
func (r *Runner) Recover(ctx context.Context) {
	var recs []record
	_ = r.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).ForEach(func(_, v []byte) error {
			var rec record
			if json.Unmarshal(v, &rec) == nil {
				recs = append(recs, rec)
			}
			return nil
		})
	})
	for _, rec := range recs {
		if h, ok := r.handlers[rec.Type].(Resumer); ok && rec.Job != nil && rec.State != nil && rec.Phase == api.JobRunning {
			r.resume(ctx, h, rec)
			continue
		}
		msg := fmt.Sprintf("agent restarted while the job was in %s", rec.Phase)
		_, err := r.rep.Report(ctx, rec.ID, api.JobEvent{State: api.JobFailed, Message: msg, Time: time.Now()})
		if err != nil && !errors.Is(err, client.ErrConflict) {
			r.log.Error("could not report interrupted job; will retry on next start", "job", rec.ID, "err", err)
			continue
		}
		r.log.Warn("reported interrupted job as failed", "job", rec.ID, "phase", rec.Phase)
		r.forget(rec.ID)
		r.done(rec.Type, api.JobFailed)
	}
}

// resume continues a handed-off job in this process.
func (r *Runner) resume(parent context.Context, h Resumer, rec record) {
	j := *rec.Job
	ctx, cancel := context.WithCancel(context.WithValue(parent, checkpointKey{}, checkpointer{r: r, job: j}))
	defer cancel()
	r.mu.Lock()
	r.running[j.ID] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, j.ID)
		r.mu.Unlock()
	}()
	log := r.log.With("job", j.ID, "type", j.Type)
	log.Info("resuming job after restart")
	progress := func(msg string, frac float64) {
		_ = r.report(ctx, j.ID, api.JobEvent{Message: msg, Progress: frac})
	}
	result, err := func() (res json.RawMessage, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("handler panic: %v", p)
			}
		}()
		if res, err = h.Resume(ctx, j, rec.State, progress); err != nil {
			return nil, err
		}
		if err := r.enter(ctx, j, api.JobPostcheck); err != nil {
			return nil, err
		}
		if err := h.Postcheck(ctx, j, progress); err != nil {
			return nil, fmt.Errorf("postcheck: %w", err)
		}
		return res, nil
	}()
	r.finish(ctx, log, j, result, err)
}

// errAbort means the controller no longer wants this job (e.g. canceled); stop silently.
var errAbort = errors.New("job abandoned")

// Execute runs j to completion. The job arrives in state ACCEPTED.
func (r *Runner) Execute(parent context.Context, j api.Job) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	r.mu.Lock()
	r.running[j.ID] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, j.ID)
		r.mu.Unlock()
	}()

	log := r.log.With("job", j.ID, "type", j.Type)
	log.Info("job started")
	r.save(record{ID: j.ID, Type: j.Type, Phase: api.JobAccepted, StartedAt: time.Now()})

	result, err := r.phases(context.WithValue(ctx, checkpointKey{}, checkpointer{r: r, job: j}), j)
	r.finish(ctx, log, j, result, err)
}

// finish reports the outcome and forgets the job, unless it is handed off or the report failed.
func (r *Runner) finish(ctx context.Context, log *slog.Logger, j api.Job, result json.RawMessage, err error) {
	switch {
	case errors.Is(err, ErrHandoff):
		log.Info("job handed off to the next agent process")
		return // keep the record
	case errors.Is(err, errAbort):
		log.Warn("job abandoned at the controller's request")
	case err != nil:
		log.Error("job failed", "err", err)
		if rerr := r.report(ctx, j.ID, api.JobEvent{State: api.JobFailed, Message: err.Error()}); rerr != nil && !errors.Is(rerr, errAbort) {
			log.Error("could not report failure; it will be reported after restart", "err", rerr)
			return // keep the record so Recover reports it
		}
		r.done(j.Type, api.JobFailed)
	default:
		if rerr := r.report(ctx, j.ID, api.JobEvent{State: api.JobSucceeded, Result: result}); rerr != nil && !errors.Is(rerr, errAbort) {
			log.Error("could not report success", "err", rerr)
			return
		}
		log.Info("job succeeded")
		r.done(j.Type, api.JobSucceeded)
	}
	r.forget(j.ID)
}

func (r *Runner) phases(ctx context.Context, j api.Job) (result json.RawMessage, err error) {
	h, ok := r.handlers[j.Type]
	if !ok {
		return nil, fmt.Errorf("job type %q is not supported by this agent", j.Type)
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("handler panic: %v", p)
		}
	}()
	progress := func(msg string, frac float64) {
		_ = r.report(ctx, j.ID, api.JobEvent{Message: msg, Progress: frac})
	}
	if err := r.enter(ctx, j, api.JobPrecheck); err != nil {
		return nil, err
	}
	if err := h.Precheck(ctx, j, progress); err != nil {
		return nil, fmt.Errorf("precheck: %w", err)
	}
	if err := r.enter(ctx, j, api.JobRunning); err != nil {
		return nil, err
	}
	var after func()
	if r.Around != nil {
		after = r.Around(ctx, j)
	}
	result, err = h.Run(ctx, j, progress)
	if after != nil {
		after()
	}
	if err != nil {
		return nil, err
	}
	if err := r.enter(ctx, j, api.JobPostcheck); err != nil {
		return nil, err
	}
	if err := h.Postcheck(ctx, j, progress); err != nil {
		return nil, fmt.Errorf("postcheck: %w", err)
	}
	return result, nil
}

// enter reports the new phase and records it locally.
func (r *Runner) enter(ctx context.Context, j api.Job, s api.JobState) error {
	if err := r.report(ctx, j.ID, api.JobEvent{State: s}); err != nil {
		return err
	}
	r.save(record{ID: j.ID, Type: j.Type, Phase: s, StartedAt: time.Now()})
	return nil
}

// report retries transient failures; a conflict aborts the job.
func (r *Runner) report(ctx context.Context, id string, ev api.JobEvent) error {
	ev.Time = time.Now()
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		_, err := r.rep.Report(ctx, id, ev)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, client.ErrConflict):
			return fmt.Errorf("%w: %v", errAbort, err)
		case attempt >= 5 || ctx.Err() != nil:
			return err
		}
		r.log.Warn("report failed, retrying", "job", id, "attempt", attempt, "err", err)
		select {
		case <-time.After(backoff):
			backoff *= 2
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *Runner) save(rec record) {
	if err := r.saveErr(rec); err != nil {
		r.log.Error("state db write failed", "job", rec.ID, "err", err)
	}
}

// saveErr writes rec, keeping the job and checkpoint state of an earlier record.
func (r *Runner) saveErr(rec record) error {
	return r.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		if rec.State == nil {
			var old record
			if v := b.Get([]byte(rec.ID)); v != nil && json.Unmarshal(v, &old) == nil {
				rec.Job, rec.State = old.Job, old.State
			}
		}
		v, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return b.Put([]byte(rec.ID), v)
	})
}

func (r *Runner) forget(id string) {
	if err := r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucket).Delete([]byte(id)) }); err != nil {
		r.log.Error("state db delete failed", "job", id, "err", err)
	}
}
