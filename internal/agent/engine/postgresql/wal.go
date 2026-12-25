package postgresql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/pgwal"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// WAL shipping for PITR (docs/postgresql.md PG5, 7.3): archive_command copies each finished
// WAL file into Paths.Archive; the agent uploads what it finds there and deletes it. The server
// switches files every archive_timeout (5 minutes), so the bucket is at most that far behind.

// WALPrefix is where the WAL files of one cluster (one system identifier) go.
func WALPrefix(env api.Env, host, systemID string) string {
	return pgwal.Prefix(string(env), host, systemID)
}

// WALShipper uploads archived WAL files while the server is managed, PITR is on and a bucket
// is configured. It is paused while an update or a restore replaces the server.
type WALShipper struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	// Enabled says whether PITR is on in the host's backup settings; nil means on.
	Enabled func() bool
	Env     api.Env
	Host    string
	Log     *slog.Logger

	mu       sync.Mutex
	paused   int
	sysID    string
	caughtUp time.Time
	lastErr  string
}

// Pause stops shipping until the returned function is called; a pass in progress finishes first.
func (s *WALShipper) Pause() func() {
	s.mu.Lock()
	s.paused++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.paused--
		s.mu.Unlock()
	}
}

// Lag is the time since the archive directory was last empty (everything in the bucket).
func (s *WALShipper) Lag() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caughtUp.IsZero() {
		return 0, false
	}
	return time.Since(s.caughtUp), true
}

// Run ships every interval until ctx ends.
func (s *WALShipper) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		err := s.Pass(ctx)
		s.mu.Lock()
		if err != nil && ctx.Err() == nil {
			if err.Error() != s.lastErr && s.Log != nil {
				s.Log.Error("WAL shipping", "err", err)
			}
			s.lastErr = err.Error()
		} else {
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

// Pass ships what is in the archive directory.
func (s *WALShipper) Pass(ctx context.Context) error { return s.run(ctx, false) }

// Flush switches to a new WAL file, waits for the server to archive the current one and ships
// everything (before a restore replaces the data directory). It works while paused.
func (s *WALShipper) Flush(ctx context.Context) error {
	if s.Managed() && (s.Enabled == nil || s.Enabled()) {
		if name, err := s.Query(ctx, "SELECT pg_walfile_name(pg_switch_wal())"); err == nil && pgwal.IsSegment(name) {
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				last, err := s.Query(ctx, "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver")
				if err != nil || (len(last) >= 24 && last[:24] >= name) {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
				}
			}
		}
	}
	return s.run(ctx, true)
}

func (s *WALShipper) run(ctx context.Context, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused > 0 && !force {
		return nil
	}
	err := s.pass(ctx)
	if errors.Is(err, errIdle) {
		s.caughtUp = time.Time{}
		return nil
	}
	return err
}

func (s *WALShipper) pass(ctx context.Context) error {
	if !s.Managed() || (s.Enabled != nil && !s.Enabled()) {
		return errIdle
	}
	opts, err := s.Settings()
	if err != nil || !archiving(opts) {
		return errIdle
	}
	bucket, err := s.Bucket(ctx)
	if err != nil {
		return errIdle
	}
	files, err := archived(s.Paths.Archive)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		if s.sysID == "" {
			if s.sysID, err = s.SystemID(ctx, opts["data_directory"]); err != nil {
				return err
			}
		}
		prefix := WALPrefix(s.Env, s.Host, s.sysID)
		for _, name := range files {
			path := filepath.Join(s.Paths.Archive, name)
			f, err := os.Open(path)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			err = bucket.Put(ctx, prefix+name, f)
			f.Close()
			if err != nil {
				return fmt.Errorf("uploading %s: %w", name, err)
			}
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	s.caughtUp = time.Now()
	return nil
}

// ForgetSystemID makes the next pass read the system identifier again (a restore replaced the
// data directory).
func (s *WALShipper) ForgetSystemID() {
	s.mu.Lock()
	s.sysID = ""
	s.mu.Unlock()
}

// archived lists the finished files in the archive directory: history files first (a restore
// needs them before the segments of their timeline), then by name.
func archived(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && pgwal.IsName(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		hi, hj := pgwal.IsHistory(out[i]), pgwal.IsHistory(out[j])
		if hi != hj {
			return hi
		}
		return out[i] < out[j]
	})
	return out, nil
}

// SystemID reads the cluster's system identifier with pg_controldata (works while the server
// is down).
func (e *Engine) SystemID(ctx context.Context, datadir string) (string, error) {
	cmd := exec.CommandContext(ctx, e.bin("pg_controldata"), "-D", datadir)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("pg_controldata: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return ControlValue(string(out), "Database system identifier")
}

// ControlValue returns one field of pg_controldata output.
func ControlValue(out, field string) (string, error) {
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == field {
			return strings.TrimSpace(v), nil
		}
	}
	return "", fmt.Errorf("pg_controldata has no %q", field)
}
