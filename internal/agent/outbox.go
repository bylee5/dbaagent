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
	"github.com/bylee5/dbaagent/internal/api"
)

// outbox keeps backup records on disk until the controller has them. Scheduled backups run
// while the controller is down (D5); their records must not be lost.
type outbox struct {
	dir  string
	send func(ctx context.Context, b api.Backup) error
	log  *slog.Logger
	kick chan struct{}
}

func newOutbox(dir string, send func(context.Context, api.Backup) error, log *slog.Logger) (*outbox, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &outbox{dir: dir, send: send, log: log, kick: make(chan struct{}, 1)}, nil
}

// Record stores b and asks the loop to send it.
func (o *outbox) Record(b api.Backup) {
	raw, _ := json.Marshal(b)
	path := filepath.Join(o.dir, b.ID+".json")
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil || os.Rename(path+".tmp", path) != nil {
		o.log.Error("backup record not saved", "backup", b.ID, "err", err)
		return
	}
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// flush sends every stored record, oldest first, and removes the ones the controller took.
func (o *outbox) flush(ctx context.Context) {
	ents, _ := os.ReadDir(o.dir)
	var names []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // backup IDs start with the time
	for _, n := range names {
		path := filepath.Join(o.dir, n)
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var b api.Backup
		if json.Unmarshal(raw, &b) != nil {
			o.log.Error("dropping unreadable backup record", "file", path)
			_ = os.Remove(path)
			continue
		}
		if err := o.send(ctx, b); err != nil {
			var se *client.StatusError
			if errors.As(err, &se) && se.Code/100 == 4 || errors.Is(err, client.ErrConflict) {
				// refused for good (e.g. a malformed record): retrying cannot help
				o.log.Error("controller refused a backup record; dropped", "backup", b.ID, "err", err)
				_ = os.Remove(path)
				continue
			}
			if ctx.Err() == nil {
				o.log.Debug("backup record not sent; retrying later", "backup", b.ID, "err", err)
			}
			return
		}
		_ = os.Remove(path)
	}
}

func (o *outbox) loop(ctx context.Context, every time.Duration) {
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
