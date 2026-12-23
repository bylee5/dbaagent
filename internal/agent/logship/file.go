package logship

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// pos is where a source stopped (4.2 step 1): a file is (dev, inode, offset), the journal a cursor.
type pos struct {
	Dev    uint64 `json:"dev,omitempty"`
	Ino    uint64 `json:"ino,omitempty"`
	Off    int64  `json:"off,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

var posBucket = []byte("logship")

// posStore keeps positions in logship.db under the state directory.
type posStore struct{ db *bolt.DB }

func openPosStore(path string) (*posStore, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	if err := db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucketIfNotExists(posBucket); return err }); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &posStore{db: db}, nil
}

func (s *posStore) get(name string) (pos, bool) {
	var p pos
	var ok bool
	_ = s.db.View(func(tx *bolt.Tx) error {
		if b := tx.Bucket(posBucket).Get([]byte(name)); b != nil {
			ok = json.Unmarshal(b, &p) == nil
		}
		return nil
	})
	return p, ok
}

func (s *posStore) put(name string, p pos) error {
	b, _ := json.Marshal(p)
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(posBucket).Put([]byte(name), b) })
}

func (s *posStore) close() error { return s.db.Close() }

// fileSource reads one log file and follows it across rotation (4.2).
type fileSource struct {
	*shipper
	path     func() (string, error)
	store    *posStore
	framer   *logparse.Framer
	backfill time.Duration
	poll     time.Duration // between reads at the end of the file
	retry    time.Duration // between looks for a missing file (4.2 step 5)
}

func (f *fileSource) run(ctx context.Context) {
	p, have := f.store.get(f.name)
	first := !have
	for ctx.Err() == nil {
		path, err := f.path()
		if err != nil {
			f.setState(api.LogStateWaiting, err.Error())
			sleep(ctx, f.retry)
			continue
		}
		f.setFile(path)
		fh, err := os.Open(path)
		if err != nil {
			msg := ""
			if !errors.Is(err, os.ErrNotExist) {
				msg = err.Error()
			}
			f.setState(api.LogStateWaiting, msg)
			if first && errors.Is(err, os.ErrNotExist) && f.backfill <= 0 {
				// the file did not exist yet: when it appears, all of it is new
				first, p = false, pos{}
			}
			sleep(ctx, f.retry)
			continue
		}
		fi, err := fh.Stat()
		if err != nil {
			_ = fh.Close()
			f.setState(api.LogStateWaiting, err.Error())
			sleep(ctx, f.retry)
			continue
		}
		dev, ino := fileID(fi)
		var off int64
		skip := false
		switch {
		case first && f.backfill > 0:
			f.cutoff = f.now().Add(-f.backfill)
		case first:
			off, skip = fi.Size(), true // start at the end (4.2 step 1)
		case p.Dev != dev || p.Ino != ino:
			// another file than the one read before: rotated while the agent was stopped. Read the
			// rest of the old one if it is still there under a rotated name, else count a gap.
			if p.Ino != 0 {
				f.drainOld(ctx, path, p)
			}
			off = 0
		case p.Off > fi.Size():
			off = 0 // truncated (copytruncate)
		default:
			off = p.Off
		}
		first = false
		if st := f.status(); st.State == api.LogStateWaiting {
			f.setState(api.LogStateOK, "")
		}
		err = f.tail(ctx, fh, path, dev, ino, off, skip, false)
		_ = fh.Close()
		if err != nil && ctx.Err() == nil {
			f.setState(api.LogStateFailing, err.Error())
			sleep(ctx, f.retry)
		}
		p, _ = f.store.get(f.name)
	}
}

// drainOld reads what is left of the file p was in, found by its inode next to path.
func (f *fileSource) drainOld(ctx context.Context, path string, p pos) {
	dir := filepath.Dir(path)
	ents, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range ents {
			fi, err := e.Info()
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			if d, i := fileID(fi); d != p.Dev || i != p.Ino {
				continue
			}
			if fi.Size() <= p.Off {
				return // read to the end before the rotation
			}
			fh, err := os.Open(filepath.Join(dir, e.Name()))
			if err != nil {
				break
			}
			err = f.tail(ctx, fh, path, p.Dev, p.Ino, p.Off, false, true)
			_ = fh.Close()
			if err == nil {
				return
			}
			break
		}
	}
	f.log.Warn("log file rotated while the agent was stopped; its end was not read", "path", path)
	f.addGap()
}

// tail reads fh from off until the file at path is another one (rotation) or ctx ends. skip drops
// the first partial line when starting at the end of a file being written. drain reads a rotated
// file to its end and returns.
func (f *fileSource) tail(ctx context.Context, fh *os.File, path string, dev, ino uint64, off int64, skip, drain bool) error {
	if _, err := fh.Seek(off, io.SeekStart); err != nil {
		return err
	}
	if skip && off > 0 {
		b := make([]byte, 1)
		if _, err := fh.ReadAt(b, off-1); err == nil && b[0] == '\n' {
			skip = false // the end is a line boundary
		}
	} else {
		skip = false
	}
	prefix := strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10) + ":"
	buf := make([]byte, 256<<10)
	var carry []byte
	next := off // offset of the first byte of carry
	lastLine := f.now()
	saved := off
	var missingSince, replacedSince time.Time

	save := func() error {
		safe := next
		if f.framer.Pending() {
			safe = f.framer.PendingOffset()
		}
		if safe == saved {
			return nil
		}
		saved = safe
		return f.store.put(f.name, pos{Dev: dev, Ino: ino, Off: safe})
	}
	flush := func() error {
		if f.pending() {
			if err := f.flush(ctx); err != nil {
				return err
			}
		}
		return save()
	}
	emit := func(fr logparse.Frame) error {
		rec := logparse.Record{Key: prefix + strconv.FormatInt(fr.Offset, 10), Text: fr.Text, Truncated: fr.Truncated, Time: f.now()}
		if f.add(ctx, rec) {
			return flush()
		}
		return nil
	}
	push := func(line []byte, at int64) error {
		lastLine = f.now()
		if skip {
			skip = false
			return nil
		}
		if fr, ok := f.framer.Push(string(bytes.TrimSuffix(line, []byte{'\r'})), at); ok {
			return emit(fr)
		}
		return nil
	}

	for {
		n, rerr := fh.Read(buf)
		if n > 0 {
			carry = append(carry, buf[:n]...)
			start := 0
			for {
				i := bytes.IndexByte(carry[start:], '\n')
				if i < 0 {
					break
				}
				if err := push(carry[start:start+i], next); err != nil {
					return err
				}
				next += int64(i + 1)
				start += i + 1
			}
			carry = append(carry[:0], carry[start:]...)
			if len(carry) > logparse.MaxRecord { // a line without end: take what there is
				if err := push(carry, next); err != nil {
					return err
				}
				next += int64(len(carry))
				carry = carry[:0]
			}
			continue
		}
		if rerr != nil && rerr != io.EOF {
			return rerr
		}
		moved := false
		// at the end of what is written so far
		if f.framer.Pending() && f.now().Sub(lastLine) >= idleFlush {
			if fr, ok := f.framer.Flush(); ok {
				if err := emit(fr); err != nil {
					return err
				}
			}
		}
		if f.pending() && (f.due() || !f.framer.Pending()) && f.now().Sub(lastLine) >= time.Second {
			if err := flush(); err != nil {
				return err
			}
		}
		if !f.pending() {
			if err := save(); err != nil {
				return err
			}
			if !f.framer.Pending() && len(carry) == 0 {
				f.caughtUp()
			}
		}
		switch rotation(path, dev, ino, next+int64(len(carry))) {
		case fileSame:
			missingSince, replacedSince = time.Time{}, time.Time{}
		case fileReplaced:
			// the server may write to the old file until it reopens: wait for it to go quiet
			if replacedSince.IsZero() {
				replacedSince = f.now()
			}
			moved = f.now().Sub(replacedSince) >= idleFlush && f.now().Sub(lastLine) >= idleFlush
		case fileMissing:
			// renamed and the new file not made yet (logrotate before the server reopens): keep
			// reading the old one; give up after f.retry so a deleted file is not held open
			if missingSince.IsZero() {
				missingSince = f.now()
			}
			moved = f.now().Sub(missingSince) >= f.retry
		default:
			moved = true
		}
		if drain || moved {
			// the old handle is at its end: finish its last record and move on (4.2 step 4)
			if len(carry) > 0 {
				if err := push(carry, next); err != nil {
					return err
				}
				next += int64(len(carry))
				carry = carry[:0]
			}
			if fr, ok := f.framer.Flush(); ok {
				if err := emit(fr); err != nil {
					return err
				}
			}
			return flush()
		}
		if !sleep(ctx, f.poll) {
			return ctx.Err()
		}
	}
}

// What path names now, against the file being read.
const (
	fileSame      = iota
	fileMissing   // nothing at path
	fileReplaced  // another file (rotated)
	fileTruncated // the same file cut shorter than what was read (copytruncate)
)

func rotation(path string, dev, ino uint64, read int64) int {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileMissing
		}
		return fileSame
	}
	if d, i := fileID(fi); d != dev || i != ino {
		return fileReplaced
	}
	if fi.Size() < read {
		return fileTruncated
	}
	return fileSame
}

// sleep waits d or until ctx ends; it reports whether ctx is still alive.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
