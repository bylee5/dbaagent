package logship

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// MySQL binlog source (docs/log-collection.md 3.2, 11.1, LA12): the agent reads the server's
// binlog files in index order with its own position (apart from PITR shipping) and sends a
// per-minute change summary, DDL, big transactions and security events. Row values are dropped
// as soon as they are counted.

// binlogCursor is the saved position: where to read again and the newest minute already sent.
type binlogCursor struct {
	logparse.BinlogPos
	LastClosed time.Time `json:"last_closed,omitempty"`
}

type binlogSource struct {
	*shipper
	store *posStore
	index func() (string, error) // the binlog index file; "" when binlog is off
	poll  time.Duration
	retry time.Duration
	sum   *logparse.BinlogSummary
	// p is kept across rounds: a transaction cut at the end of the file goes on in the next
	// round with the table maps read before the cut.
	p *replication.BinlogParser
}

func (b *binlogSource) load() (binlogCursor, bool) {
	p, ok := b.store.get(b.name)
	if !ok || p.Cursor == "" {
		return binlogCursor{}, false
	}
	var c binlogCursor
	if json.Unmarshal([]byte(p.Cursor), &c) != nil || c.File == "" {
		return binlogCursor{}, false
	}
	return c, true
}

func (b *binlogSource) save(c binlogCursor) {
	j, _ := json.Marshal(c)
	if err := b.store.put(b.name, pos{Cursor: string(j)}); err != nil {
		b.log.Warn("log position not saved", "err", err)
	}
}

func (b *binlogSource) run(ctx context.Context) {
	cur, have := b.load()
	b.sum.LastClosed = cur.LastClosed
	// rd is where reading goes on; the saved position (Resume) may be behind it, at the first
	// transaction of a minute not sent yet.
	rd := cur.BinlogPos
	for ctx.Err() == nil {
		idx, err := b.index()
		if err != nil || idx == "" {
			msg := "binlog is off"
			if err != nil {
				msg = err.Error()
			}
			b.setState(api.LogStateWaiting, msg)
			sleep(ctx, b.retry)
			continue
		}
		files, err := readBinlogIndex(idx)
		if err != nil || len(files) == 0 {
			msg := "no binlog files yet"
			if err != nil {
				msg = err.Error()
			}
			b.setState(api.LogStateWaiting, msg)
			sleep(ctx, b.retry)
			continue
		}
		if !have {
			// start at the end of the newest file (4.2 step 1; backfill is not used for binlog)
			last := files[len(files)-1]
			end, err := binlogEnd(last)
			if err != nil {
				b.setState(api.LogStateFailing, err.Error())
				sleep(ctx, b.retry)
				continue
			}
			cur, have = binlogCursor{BinlogPos: logparse.BinlogPos{File: filepath.Base(last), Off: end}}, true
			rd = cur.BinlogPos
			b.save(cur)
		}
		i := indexOf(files, rd.File)
		if i < 0 {
			// purged before it was read to the end: count a gap and go on with the oldest file
			b.addGap()
			b.log.Warn("binlog file gone before it was read", "file", rd.File)
			rd = logparse.BinlogPos{File: filepath.Base(files[0]), Off: 4}
			i = 0
		}
		b.setFile(files[i])
		end, size, err := b.readFile(ctx, files[i], rd.Off)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.setState(api.LogStateFailing, err.Error())
			sleep(ctx, b.retry)
			continue
		}
		b.addRows(ctx, b.sum.CloseMinutes(b.now(), false))
		if err := b.flush(ctx); err != nil {
			return // only ctx ends a flush
		}
		rd = logparse.BinlogPos{File: filepath.Base(files[i]), Off: end}
		moved := false
		if end >= size && i+1 < len(files) {
			// this file is complete and a newer one exists (a transaction never spans two files)
			rd, moved = logparse.BinlogPos{File: filepath.Base(files[i+1]), Off: 4}, true
		}
		cur = binlogCursor{BinlogPos: b.sum.Resume(rd), LastClosed: b.sum.LastClosed}
		b.save(cur)
		if st := b.status(); st.State != api.LogStateOK || st.Error != "" {
			b.setState(api.LogStateOK, "")
		}
		if !moved {
			if !b.sum.Pending() {
				b.caughtUp()
			}
			sleep(ctx, b.poll)
		}
	}
}

// readFile reads the complete events of path from off. It returns the end of the last complete
// event and the file's size; an event cut at the end of the file is read on a later round.
func (b *binlogSource) readFile(ctx context.Context, path string, off int64) (int64, int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return off, 0, err
	}
	size := fi.Size()
	if off > size || off < 4 {
		// the file is shorter than the position: a new file under the old name (RESET)
		if off > size {
			b.addGap()
		}
		off = 4
	}
	if off == size {
		return off, size, nil
	}
	name := filepath.Base(path)
	if b.p == nil {
		b.p = newBinlogParser()
	}
	end := off
	err = b.p.ParseFile(path, off, func(ev *replication.BinlogEvent) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		start := int64(ev.Header.LogPos) - int64(ev.Header.EventSize)
		if start < off {
			return nil // the format description read before seeking
		}
		b.addRows(ctx, b.sum.Add(ev, logparse.BinlogPos{File: name, Off: start}))
		end = int64(ev.Header.LogPos)
		if b.full() {
			return b.flush(ctx)
		}
		return nil
	})
	if err == nil || ctx.Err() != nil {
		return end, size, nil
	}
	// what is left after end: an event still being written, or one the parser cannot read
	if n, herr := eventSizeAt(path, end); herr == nil && end+n <= size {
		b.log.Warn("binlog event skipped", "file", name, "pos", end, "err", err)
		b.addGap()
		return end + n, size, nil
	}
	return end, size, nil
}

func newBinlogParser() *replication.BinlogParser {
	p := replication.NewBinlogParser()
	p.SetVerifyChecksum(false)
	p.SetParseTime(false)
	p.SetRawMode(false)
	p.SetIgnoreJSONDecodeError(true)
	p.SetPayloadDecoderConcurrency(1)
	return p
}

// eventSizeAt reads the size of the event starting at off.
func eventSizeAt(path string, off int64) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	h := make([]byte, replication.EventHeaderSize)
	if _, err := f.ReadAt(h, off); err != nil {
		return 0, err
	}
	n := int64(binary.LittleEndian.Uint32(h[9:13]))
	if n < replication.EventHeaderSize {
		return 0, fmt.Errorf("bad event size %d at %d", n, off)
	}
	return n, nil
}

// binlogEnd is the end of the last complete event of a binlog file (headers only).
func binlogEnd(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil || string(magic) != "\xfebin" {
		return 0, fmt.Errorf("%s is not a binlog file", path)
	}
	off := int64(4)
	h := make([]byte, replication.EventHeaderSize)
	for {
		if _, err := f.ReadAt(h, off); err != nil {
			return off, nil
		}
		n := int64(binary.LittleEndian.Uint32(h[9:13]))
		if n < replication.EventHeaderSize || off+n > fi.Size() {
			return off, nil
		}
		off += n
	}
}

// readBinlogIndex lists the files of a binlog index in order, relative names next to it.
func readBinlogIndex(index string) ([]string, error) {
	f, err := os.Open(index)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" {
			continue
		}
		if !filepath.IsAbs(l) {
			l = filepath.Join(filepath.Dir(index), filepath.Base(l))
		}
		out = append(out, l)
	}
	return out, sc.Err()
}

func indexOf(files []string, name string) int {
	for i, f := range files {
		if filepath.Base(f) == name {
			return i
		}
	}
	return -1
}
