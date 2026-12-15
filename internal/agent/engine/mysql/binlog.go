package mysql

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Binary log shipping for PITR (DESIGN 7.4). The agent reads the server's own binlog files
// from disk instead of streaming them with `mysqlbinlog --read-from-remote-server
// --stop-never`: no extra connection or process to supervise, and the files still on disk
// are shipped even after mysqld died. A closed file is uploaded once; the active one every
// ActiveEvery (5 minutes → RPO 5 minutes, DESIGN 8.1), cut at the last complete event.

// BinlogPrefix is where the binlog files of one server (one server_uuid) go.
func BinlogPrefix(env api.Env, host, serverUUID string) string {
	return fmt.Sprintf("backups/%s/%s/mysql/binlog/%s/", env, host, serverUUID)
}

var binlogMagic = []byte{0xfe, 'b', 'i', 'n'}

// eventHeaderLen is the size of a v4 binlog event header; event_size is at offset 9.
const eventHeaderLen = 19

// CompleteLength returns how many bytes of a binlog file hold whole events: a file being
// written may end in the middle of one.
func CompleteLength(r io.ReaderAt, size int64) (int64, error) {
	if size < int64(len(binlogMagic)) {
		return 0, nil
	}
	magic := make([]byte, 4)
	if _, err := r.ReadAt(magic, 0); err != nil {
		return 0, err
	}
	if string(magic) != string(binlogMagic) {
		return 0, fmt.Errorf("not a plain binary log (magic %x): binlog_encryption is not supported", magic)
	}
	off := int64(4)
	h := make([]byte, eventHeaderLen)
	for off+eventHeaderLen <= size {
		if _, err := r.ReadAt(h, off); err != nil {
			return 0, err
		}
		n := int64(binary.LittleEndian.Uint32(h[9:13]))
		if n < eventHeaderLen {
			return 0, fmt.Errorf("corrupt event at %d (size %d)", off, n)
		}
		if off+n > size {
			break
		}
		off += n
	}
	return off, nil
}

// Shipper uploads binlog files while the server is managed, its binlog is on and a bucket is
// configured. It is paused while an update or a restore replaces the server.
type Shipper struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	// Enabled says whether PITR is on in the host's backup settings; nil means on.
	Enabled     func() bool
	Env         api.Env
	Host        string
	StateFile   string        // what was shipped, so a restarted agent does not upload again
	ActiveEvery time.Duration // default 5m
	Log         *slog.Logger

	mu       sync.Mutex // held while a pass runs; Pause takes it too
	paused   int
	state    shipState
	loaded   bool
	caughtUp time.Time // when everything on disk was last in the bucket
	lastErr  string
}

type shipState struct {
	ServerUUID string           `json:"server_uuid"`
	Shipped    map[string]int64 `json:"shipped"`     // file → bytes uploaded
	ActiveAt   time.Time        `json:"active_at"`   // last upload of the active file
	LastUpload time.Time        `json:"last_upload"` // any upload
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

// Lag is the time since the bucket last held everything the server had written (PITR lag,
// dba_pitr_lag_seconds). ok is false when nothing is shipped (no binlog, no bucket).
func (s *Shipper) Lag() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caughtUp.IsZero() {
		return 0, false
	}
	return time.Since(s.caughtUp), true
}

// Run ships every interval until ctx ends.
func (s *Shipper) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			s.mu.Lock()
			if err.Error() != s.lastErr { // log each new problem once
				s.Log.Error("binlog shipping", "err", err)
				s.lastErr = err.Error()
			}
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			s.lastErr = ""
			s.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// errIdle means there is nothing to ship on this host (not an error to log).
var errIdle = errors.New("idle")

// Pass ships what is new. It returns nil when there is nothing to do.
func (s *Shipper) Pass(ctx context.Context) error { return s.run(ctx, false) }

// Flush ships everything now, the active file included (before a restore replaces the data
// directory). It works while paused.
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
	if !s.managed() || (s.Enabled != nil && !s.Enabled()) {
		return errIdle
	}
	opts, err := s.serverOptions()
	if err != nil || !binlogOn(opts) {
		return errIdle
	}
	bucket, err := s.Bucket(ctx)
	if err != nil {
		return errIdle
	}
	base := opts["log_bin"]
	if base == "" || base == "ON" || base == "1" {
		base = filepath.Join(opts["datadir"], "binlog")
	} else if !filepath.IsAbs(base) {
		base = filepath.Join(opts["datadir"], base)
	}
	files, err := binlogIndex(base + ".index")
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	uuid, err := serverUUID(opts["datadir"])
	if err != nil {
		return err
	}
	s.load()
	if s.state.ServerUUID != uuid { // a new data directory (restore, reinstall): start over
		s.state = shipState{ServerUUID: uuid, Shipped: map[string]int64{}}
	}
	every := s.ActiveEvery
	if every <= 0 {
		every = 5 * time.Minute
	}
	prefix := BinlogPrefix(s.Env, s.Host, uuid)
	behind := false
	for i, f := range files {
		path := f
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(base), filepath.Base(f))
		}
		name := filepath.Base(path)
		fi, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) { // purged between reading the index and now
				continue
			}
			return err
		}
		active := i == len(files)-1
		if s.state.Shipped[name] >= fi.Size() {
			continue
		}
		if active && !force && time.Since(s.state.ActiveAt) < every {
			behind = true
			continue
		}
		if err := s.upload(ctx, bucket, prefix+name, path, fi.Size(), active); err != nil {
			return err
		}
		if active {
			s.state.ActiveAt = time.Now()
		}
	}
	s.prune(files)
	s.save()
	if !behind {
		s.caughtUp = time.Now()
	} else if s.caughtUp.IsZero() {
		s.caughtUp = s.state.ActiveAt
	}
	return nil
}

func (s *Shipper) upload(ctx context.Context, bucket *s3store.Store, key, path string, size int64, active bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n := size
	if active {
		if n, err = CompleteLength(f, size); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if n <= s.state.Shipped[filepath.Base(path)] {
		return nil
	}
	if err := bucket.Put(ctx, key, io.NewSectionReader(f, 0, n)); err != nil {
		return err
	}
	s.state.Shipped[filepath.Base(path)] = n
	s.state.LastUpload = time.Now()
	return nil
}

// prune forgets files the server purged.
func (s *Shipper) prune(files []string) {
	keep := map[string]bool{}
	for _, f := range files {
		keep[filepath.Base(f)] = true
	}
	for f := range s.state.Shipped {
		if !keep[f] {
			delete(s.state.Shipped, f)
		}
	}
}

func (s *Shipper) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	if b, err := os.ReadFile(s.StateFile); err == nil {
		_ = json.Unmarshal(b, &s.state)
	}
	if s.state.Shipped == nil {
		s.state.Shipped = map[string]int64{}
	}
}

func (s *Shipper) save() {
	b, _ := json.Marshal(s.state)
	tmp := s.StateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.StateFile)
	}
}

// binlogIndex reads the server's binlog index file (one path per line).
func binlogIndex(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			out = append(out, l)
		}
	}
	return out, sc.Err()
}

// serverUUID reads server-uuid from the data directory's auto.cnf.
func serverUUID(datadir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(datadir, "auto.cnf"))
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "server-uuid="); ok {
			return strings.TrimSpace(v), nil
		}
	}
	return "", errors.New("no server-uuid in auto.cnf")
}
