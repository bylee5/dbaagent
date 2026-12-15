package mongodb

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Oplog shipping for PITR (DESIGN 7.8). Every Every (5 minutes → RPO 5 minutes, DESIGN 8.1)
// the agent reads local.oplog.rs after the last entry it shipped and uploads the entries as
// one gzipped BSON chunk (more when there is much), named after the range it covers
// (package oplog). The agent reads the oplog itself instead of running mongodump for it: no
// temporary config file per pass, and the exact range of each chunk is known.

// Shipper uploads the oplog while the server is managed and a bucket is configured. It is
// paused while an update or a restore replaces the server.
type Shipper struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	// Enabled says whether PITR is on in the host's backup settings; nil means on.
	Enabled   func() bool
	Env       api.Env
	Host      string
	StateFile string        // the last entry shipped, so a restarted agent goes on from there
	Every     time.Duration // default 5m
	MaxChunk  int64         // BSON bytes per chunk, default 256 MiB
	Log       *slog.Logger

	mu       sync.Mutex // held while a pass runs; Pause takes it too
	paused   int
	state    oplogState
	loaded   bool
	caughtUp time.Time // when the bucket last held every entry the server had written
	lastErr  string
}

type oplogState struct {
	ReplicaSetID string          `json:"replica_set_id"`
	Last         oplog.Timestamp `json:"last"`
	LastUpload   time.Time       `json:"last_upload"`
	Gaps         int             `json:"gaps,omitempty"` // times the oplog rolled over unshipped entries
}

// Pause stops shipping until the returned function is called; a pass in progress finishes
// first.
func (s *Shipper) Pause() func() {
	s.mu.Lock()
	s.paused++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.paused--
		s.mu.Unlock()
	}
}

// Lag is the time since the bucket last held every oplog entry (dba_pitr_lag_seconds). ok is
// false when nothing is shipped (not managed, no bucket).
func (s *Shipper) Lag() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caughtUp.IsZero() {
		return 0, false
	}
	return time.Since(s.caughtUp), true
}

// Run checks every interval until ctx ends.
func (s *Shipper) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		err := s.Pass(ctx)
		s.mu.Lock()
		switch {
		case err != nil && ctx.Err() == nil && err.Error() != s.lastErr: // log each new problem once
			s.Log.Error("oplog shipping", "err", err)
			s.lastErr = err.Error()
		case err == nil:
			s.lastErr = ""
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

var errIdle = errors.New("idle")

// Pass ships what is new when Every has passed since the last upload.
func (s *Shipper) Pass(ctx context.Context) error { return s.run(ctx, false) }

// Flush ships everything now (before a restore replaces the data). It works while paused.
func (s *Shipper) Flush(ctx context.Context) error { return s.run(ctx, true) }

func (s *Shipper) run(ctx context.Context, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused > 0 && !force {
		return nil
	}
	err := s.pass(ctx, force)
	if errors.Is(err, errIdle) {
		s.caughtUp = time.Time{}
		return nil
	}
	return err
}

func (s *Shipper) pass(ctx context.Context, force bool) error {
	if !s.Managed() || (s.Enabled != nil && !s.Enabled()) {
		return errIdle
	}
	bucket, err := s.Bucket(ctx)
	if err != nil {
		return errIdle
	}
	s.load()
	every := s.Every
	if every <= 0 {
		every = 5 * time.Minute
	}
	if !force && time.Since(s.state.LastUpload) < every {
		if s.caughtUp.IsZero() && !s.state.LastUpload.IsZero() {
			s.caughtUp = s.state.LastUpload
		}
		return nil
	}
	cl, _, err := s.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	rsid, err := replicaSetID(ctx, cl)
	if err != nil {
		return err
	}
	if s.state.ReplicaSetID != rsid { // a new replica set (restore, reinstall): a new chain
		s.state = oplogState{ReplicaSetID: rsid}
	}
	read := time.Now()
	first, last, err := oplogBounds(ctx, cl)
	if err != nil {
		return err
	}
	after := s.state.Last
	switch {
	case after.IsZero():
		after = first.Prev()
	case after.Before(first):
		// entries after the last shipped one may have been overwritten: the chain breaks here
		// and PITR across it is refused (the restore checks that chunks are contiguous)
		s.state.Gaps++
		s.Log.Error("oplog rolled over before it was shipped: PITR between these times is not possible",
			"shipped_until", after.Time(), "oldest_entry", first.Time())
		after = first.Prev()
	}
	if after.Before(last) {
		if err := s.ship(ctx, cl, bucket, oplog.Prefix(string(s.Env), s.Host, rsid), after, last); err != nil {
			s.save()
			return err
		}
	}
	s.state.LastUpload = time.Now()
	s.save()
	s.caughtUp = read
	return nil
}

// ship uploads the entries after < ts <= upto in chunks of at most MaxChunk BSON bytes.
func (s *Shipper) ship(ctx context.Context, cl *mongo.Client, bucket *s3store.Store, prefix string, after, upto oplog.Timestamp) error {
	max := s.MaxChunk
	if max <= 0 {
		max = 256 << 20
	}
	filter := bson.D{{Key: "ts", Value: bson.D{
		{Key: "$gt", Value: bson.Timestamp{T: after.T, I: after.I}},
		{Key: "$lte", Value: bson.Timestamp{T: upto.T, I: upto.I}},
	}}}
	cur, err := cl.Database("local").Collection("oplog.rs").Find(ctx, filter)
	if err != nil {
		return err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	var ch *chunk
	for cur.Next(ctx) {
		if ch == nil {
			if ch, err = newChunk(s.TmpDir, after); err != nil {
				return err
			}
		}
		t, i, ok := cur.Current.Lookup("ts").TimestampOK()
		if !ok {
			ch.discard()
			return errors.New("an oplog entry without ts")
		}
		if err := ch.add(cur.Current, oplog.Timestamp{T: t, I: i}); err != nil {
			ch.discard()
			return err
		}
		if ch.bytes >= max {
			if err := s.upload(ctx, bucket, prefix, ch); err != nil {
				return err
			}
			after, ch = ch.last, nil
		}
	}
	if err := cur.Err(); err != nil {
		if ch != nil {
			ch.discard()
		}
		return err
	}
	if ch != nil {
		return s.upload(ctx, bucket, prefix, ch)
	}
	return nil
}

func (s *Shipper) upload(ctx context.Context, bucket *s3store.Store, prefix string, ch *chunk) error {
	defer ch.discard()
	if err := ch.finish(); err != nil {
		return err
	}
	if _, err := ch.f.Seek(0, 0); err != nil {
		return err
	}
	if err := bucket.Put(ctx, prefix+oplog.Name(ch.after, ch.last), ch.f); err != nil {
		return err
	}
	s.state.Last = ch.last
	s.save()
	return nil
}

// chunk is a gzipped BSON file being written.
type chunk struct {
	f           *os.File
	gz          *gzip.Writer
	after, last oplog.Timestamp
	bytes       int64
}

func newChunk(dir string, after oplog.Timestamp) (*chunk, error) {
	f, err := os.CreateTemp(dir, "oplog-*.bson.gz")
	if err != nil {
		return nil, err
	}
	return &chunk{f: f, gz: gzip.NewWriter(f), after: after}, nil
}

func (c *chunk) add(doc []byte, ts oplog.Timestamp) error {
	if _, err := c.gz.Write(doc); err != nil {
		return err
	}
	c.bytes += int64(len(doc))
	c.last = ts
	return nil
}

func (c *chunk) finish() error { return c.gz.Close() }

func (c *chunk) discard() {
	c.f.Close()
	os.Remove(c.f.Name())
}

func (s *Shipper) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	if b, err := os.ReadFile(s.StateFile); err == nil {
		_ = json.Unmarshal(b, &s.state)
	}
}

func (s *Shipper) save() {
	b, _ := json.Marshal(s.state)
	tmp := s.StateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.StateFile)
	}
}

// String describes the shipper's position (logs, tests).
func (s *Shipper) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("replica set %s shipped until %s", s.state.ReplicaSetID, s.state.Last.Time().Format(time.RFC3339))
}
