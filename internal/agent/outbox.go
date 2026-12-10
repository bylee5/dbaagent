package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
)

// outbox keeps records on disk until the controller has them. Scheduled backups and config
// changes happen while the controller is down (D5); their records must not be lost.
type outbox[T any] struct {
	dir  string
	name func(T) string // file name; sorts in sending order
	send func(ctx context.Context, v T) error
	log  *slog.Logger
	kick chan struct{}
}

func newOutbox[T any](dir string, name func(T) string, send func(context.Context, T) error, log *slog.Logger) (*outbox[T], error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &outbox[T]{dir: dir, name: name, send: send, log: log, kick: make(chan struct{}, 1)}, nil
}

// Record stores v and asks the loop to send it.
func (o *outbox[T]) Record(v T) {
	raw, _ := json.Marshal(v)
	id := o.name(v)
	path := filepath.Join(o.dir, id+".json")
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil || os.Rename(path+".tmp", path) != nil {
		o.log.Error("record not saved", "record", id, "err", err)
		return
	}
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// flush sends every stored record, oldest first, and removes the ones the controller took.
func (o *outbox[T]) flush(ctx context.Context) {
	ents, _ := os.ReadDir(o.dir)
	var names []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // names start with the time
	for _, n := range names {
		path := filepath.Join(o.dir, n)
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var v T
		if json.Unmarshal(raw, &v) != nil {
			o.log.Error("dropping unreadable record", "file", path)
			_ = os.Remove(path)
			continue
		}
		if err := o.send(ctx, v); err != nil {
			var se *client.StatusError
			if errors.As(err, &se) && se.Code/100 == 4 || errors.Is(err, client.ErrConflict) {
				// refused for good (e.g. a malformed record): retrying cannot help
				o.log.Error("controller refused a record; dropped", "file", n, "err", err)
				_ = os.Remove(path)
				continue
			}
			if ctx.Err() == nil {
				o.log.Debug("record not sent; retrying later", "file", n, "err", err)
			}
			return
		}
		_ = os.Remove(path)
	}
}

func (o *outbox[T]) loop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		o.flush(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-o.kick:
		}
	}
}
