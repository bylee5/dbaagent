package logship

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// journalRound is the most entries read in one round; the next round continues at once.
const journalRound = 5000

// journalCmd starts journalctl with args and returns its standard output. The caller closes the
// reader, which stops the process.
type journalCmd func(ctx context.Context, args []string) (io.ReadCloser, error)

// execJournal runs the real journalctl.
func execJournal(ctx context.Context, args []string) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &procReader{ReadCloser: out, stop: func() { cancel(); _ = cmd.Wait() }}, nil
}

type procReader struct {
	io.ReadCloser
	stop func()
}

func (p *procReader) Close() error { p.stop(); return nil }

// journalSource reads systemd journal entries after a saved cursor (3.2: journal:system,
// journal:dba-agent).
type journalSource struct {
	*shipper
	store    *posStore
	unit     string // "" for the whole journal
	backfill time.Duration
	every    time.Duration
	cmd      journalCmd
}

func (j *journalSource) args(cursor string) []string {
	a := []string{"-o", "json", "--no-pager"}
	if j.unit != "" {
		a = append(a, "-u", j.unit)
	}
	if cursor != "" {
		return append(a, "--after-cursor", cursor)
	}
	return append(a, fmt.Sprintf("--since=-%dmin", int(j.backfill.Minutes())))
}

func (j *journalSource) run(ctx context.Context) {
	p, _ := j.store.get(j.name)
	if p.Cursor == "" && j.backfill <= 0 {
		// first start: begin at the newest entry (4.2 step 1)
		c, err := j.lastCursor(ctx)
		if err != nil {
			j.setState(api.LogStateWaiting, err.Error())
		} else if c != "" {
			p.Cursor = c
			_ = j.store.put(j.name, p)
		}
	}
	if j.backfill > 0 && p.Cursor == "" {
		j.cutoff = j.now().Add(-j.backfill)
	}
	for ctx.Err() == nil {
		n, cursor, err := j.round(ctx, p.Cursor)
		switch {
		case err != nil && ctx.Err() == nil:
			j.setState(api.LogStateWaiting, err.Error())
		case err == nil && j.status().State == api.LogStateWaiting:
			j.setState(api.LogStateOK, "")
		}
		if cursor != "" && cursor != p.Cursor {
			p.Cursor = cursor
			_ = j.store.put(j.name, p)
		}
		if n >= journalRound {
			continue
		}
		if err == nil {
			j.caughtUp()
		}
		sleep(ctx, j.every)
	}
}

func (j *journalSource) lastCursor(ctx context.Context) (string, error) {
	a := []string{"-o", "json", "--no-pager", "-n", "1"}
	if j.unit != "" {
		a = append(a, "-u", j.unit)
	}
	r, err := j.cmd(ctx, a)
	if err != nil {
		return "", err
	}
	defer r.Close()
	var c string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), logparse.MaxRecord)
	for sc.Scan() {
		c = cursorOf(sc.Bytes())
	}
	return c, sc.Err()
}

// round reads up to journalRound entries after cursor, sends them and returns the last cursor
// sent. Lines the filter drops still move the cursor.
func (j *journalSource) round(ctx context.Context, cursor string) (int, string, error) {
	r, err := j.cmd(ctx, j.args(cursor))
	if err != nil {
		return 0, "", err
	}
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), logparse.MaxRecord)
	n, last, sent := 0, "", ""
	for n < journalRound && sc.Scan() {
		line := sc.Bytes()
		c := cursorOf(line)
		if c == "" {
			continue
		}
		n++
		full := j.add(ctx, logparse.Record{Key: c, Text: string(line), Time: j.now()})
		last = c
		if full {
			if err := j.flush(ctx); err != nil {
				return n, sent, err
			}
			sent = last
		}
	}
	if err := sc.Err(); err != nil && !strings.Contains(err.Error(), "file already closed") {
		if j.pending() {
			return n, sent, err // the rows read so far go out next round with the same cursor
		}
		return n, last, err
	}
	if err := j.flush(ctx); err != nil {
		return n, sent, err
	}
	return n, last, nil
}

func cursorOf(line []byte) string {
	var e struct {
		Cursor string `json:"__CURSOR"`
	}
	if json.Unmarshal(line, &e) != nil {
		return ""
	}
	return e.Cursor
}
