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

// Reporter sends job events to the controller (implemented by *client.Client).
type Reporter interface {
	Report(ctx context.Context, jobID string, ev api.JobEvent) (api.Job, error)
}

var bucket = []byte("jobs")

type record struct {
	ID        string       `json:"id"`
	Type      string       `json:"type"`
	Phase     api.JobState `json:"phase"`
	StartedAt time.Time    `json:"started_at"`
}

// Runner executes jobs one at a time.
type Runner struct {
	rep      Reporter
	db       *bolt.DB
	log      *slog.Logger
	handlers map[string]Handler

	mu      sync.Mutex
	running map[string]context.CancelFunc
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

// Recover reports every job left in the state database by a previous run as FAILED.
// Resuming from the last phase is engine-specific and comes with the engine handlers.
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
		msg := fmt.Sprintf("agent restarted while the job was in %s", rec.Phase)
		_, err := r.rep.Report(ctx, rec.ID, api.JobEvent{State: api.JobFailed, Message: msg, Time: time.Now()})
		if err != nil && !errors.Is(err, client.ErrConflict) {
			r.log.Error("could not report interrupted job; will retry on next start", "job", rec.ID, "err", err)
			continue
		}
		r.log.Warn("reported interrupted job as failed", "job", rec.ID, "phase", rec.Phase)
		r.forget(rec.ID)
	}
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

	result, err := r.phases(ctx, j)
	switch {
	case errors.Is(err, errAbort):
		log.Warn("job abandoned at the controller's request")
	case err != nil:
		log.Error("job failed", "err", err)
		if rerr := r.report(ctx, j.ID, api.JobEvent{State: api.JobFailed, Message: err.Error()}); rerr != nil && !errors.Is(rerr, errAbort) {
			log.Error("could not report failure; it will be reported after restart", "err", rerr)
			return // keep the record so Recover reports it
		}
	default:
		if rerr := r.report(ctx, j.ID, api.JobEvent{State: api.JobSucceeded, Result: result}); rerr != nil && !errors.Is(rerr, errAbort) {
			log.Error("could not report success", "err", rerr)
			return
		}
		log.Info("job succeeded")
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
	if result, err = h.Run(ctx, j, progress); err != nil {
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
	b, _ := json.Marshal(rec)
	if err := r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucket).Put([]byte(rec.ID), b) }); err != nil {
		r.log.Error("state db write failed", "job", rec.ID, "err", err)
	}
}

func (r *Runner) forget(id string) {
	if err := r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucket).Delete([]byte(id)) }); err != nil {
		r.log.Error("state db delete failed", "job", id, "err", err)
	}
}
