package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// The controller event export (docs/log-collection.md 8): every export_every one controller (the
// holder of the lease in log_export_cursor) reads the metadata rows after each kind's position,
// inserts them into the events table of their env (dba_logs_global without one) as user events,
// and moves the position only after ClickHouse took them. Time-keyed kinds are read again from
// one minute before the position; the overlap merges by row_id (6.3).

const (
	exportPage    = 1000
	exportPages   = 5 // per kind and pass
	exportOverlap = time.Minute
	exportLease   = 2 * time.Minute
	// controllerLogKeep bounds the warn+ records waiting for the next pass.
	controllerLogKeep = 1000
)

// eventRow is a row of events (6.2).
type eventRow struct {
	logparse.Meta
	Kind   string            `json:"kind"`
	Ref    string            `json:"ref"`
	Actor  string            `json:"actor"`
	Action string            `json:"action"`
	State  string            `json:"state"`
	Text   string            `json:"text"`
	Attrs  map[string]string `json:"attrs"`
}

func eventRowOf(e api.LogEvent) eventRow {
	text, _ := logparse.Clip(e.Text, logparse.MaxLine)
	attrs := e.Attrs
	if attrs == nil {
		attrs = map[string]string{}
	}
	return eventRow{Meta: logparse.Meta{TS: logparse.Time{Time: e.TS}, Env: string(e.Env), Host: e.Host, Managed: true,
		Source: "controller", RowID: xxhash.Sum64String(e.Kind + "\x00" + e.Key)},
		Kind: e.Kind, Ref: e.Ref, Actor: e.Actor, Action: e.Action, State: e.State, Text: text, Attrs: attrs}
}

type exportState struct {
	mu       sync.Mutex
	client   *clickhouse.Client
	clientAt time.Time
	owner    string
	lastErr  string
	pending  []api.LogEvent // controller_log records not yet sent
	dropped  int
}

// exportClient is the ClickHouse client of user events, rebuilt every minute.
func (s *Server) exportClient(ctx context.Context) (*clickhouse.Client, error) {
	es := &s.export
	es.mu.Lock()
	c, at := es.client, es.clientAt
	es.mu.Unlock()
	if c != nil && s.now().Sub(at) < time.Minute {
		return c, nil
	}
	pw, err := s.logSecret(ctx, logSecretEvents)
	if err != nil {
		return nil, err
	}
	ca, err := s.relay.caPEM(s.cfg.Log.CAFile)
	if err != nil {
		return nil, err
	}
	if c, err = clickhouse.New(s.cfg.Log.ClickHouseURL, chUserEvents, pw, ca); err != nil {
		return nil, err
	}
	es.mu.Lock()
	es.client, es.clientAt = c, s.now()
	es.mu.Unlock()
	return c, nil
}

func (s *Server) exportOwner() string {
	s.export.mu.Lock()
	defer s.export.mu.Unlock()
	if s.export.owner == "" {
		h, _ := os.Hostname()
		s.export.owner = h + "/" + strconv.Itoa(os.Getpid())
	}
	return s.export.owner
}

func (s *Server) runLogExport(ctx context.Context) {
	if !s.logOn() {
		return
	}
	t := time.NewTicker(s.cfg.Log.ExportEvery.D())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.logExportPass(ctx); err != nil && ctx.Err() == nil {
			s.export.mu.Lock()
			repeat := s.export.lastErr == err.Error()
			s.export.lastErr = err.Error()
			s.export.mu.Unlock()
			if !repeat {
				// Info, not Warn: a Warn would itself become a controller_log event
				s.log.Info("log export", "err", err)
			}
		} else {
			s.export.mu.Lock()
			s.export.lastErr = ""
			s.export.mu.Unlock()
		}
	}
}

// logExportPass sends what is new of every kind once.
func (s *Server) logExportPass(ctx context.Context) error {
	ok, err := s.store.ClaimLogExport(ctx, s.exportOwner(), s.now(), exportLease)
	if err != nil || !ok {
		return err
	}
	c, err := s.exportClient(ctx)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errors.New("no ClickHouse password (dbactl log secret set " + logSecretEvents + ")")
		}
		return err
	}
	for _, kind := range api.LogExportKinds {
		if err := s.exportKind(ctx, c, kind); err != nil {
			return err
		}
	}
	return s.exportControllerLog(ctx, c)
}

func timeKind(kind string) bool { return kind == api.LogEventConfChange || kind == api.LogEventDiag }

func (s *Server) exportKind(ctx context.Context, c *clickhouse.Client, kind string) error {
	pos, err := s.store.GetLogExportCursor(ctx, kind)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	from := pos
	if timeKind(kind) && pos != "" {
		t, _, err := store.ParseLogExportTimePos(pos)
		if err != nil {
			return err
		}
		from = store.LogExportTimePos(t.Add(-exportOverlap), "")
	}
	for range exportPages {
		evs, err := s.store.ListLogExport(ctx, kind, from, exportPage)
		if err != nil {
			return err
		}
		if len(evs) == 0 {
			return nil
		}
		if err := s.insertEvents(ctx, c, evs); err != nil {
			return err
		}
		from = evs[len(evs)-1].Pos
		if !timeKind(kind) || from > pos {
			// a time position only moves forward: the overlap re-reads rows before it
			if err := s.store.PutLogExportCursor(ctx, kind, from, s.now()); err != nil {
				return err
			}
			pos = from
		}
		if len(evs) < exportPage {
			return nil
		}
	}
	return nil
}

// insertEvents sends events grouped by database: env, or global without one.
func (s *Server) insertEvents(ctx context.Context, c *clickhouse.Client, evs []api.LogEvent) error {
	by := map[string]*bytes.Buffer{}
	var order []string
	for _, e := range evs {
		db := s.cfg.Log.DatabasePrefix + "_global"
		if e.Env.Valid() {
			db = s.logDatabase(e.Env)
		}
		b, ok := by[db]
		if !ok {
			b = &bytes.Buffer{}
			by[db] = b
			order = append(order, db)
		}
		j, err := json.Marshal(eventRowOf(e))
		if err != nil {
			return err
		}
		b.Write(j)
		b.WriteByte('\n')
	}
	for _, db := range order {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, _ = zw.Write(by[db].Bytes())
		_ = zw.Close()
		if err := c.Insert(ctx, db, logparse.TableEvents, gz.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

// exportControllerLog sends the controller's own warn+ records (8, controller_log).
func (s *Server) exportControllerLog(ctx context.Context, c *clickhouse.Client) error {
	es := &s.export
	es.mu.Lock()
	evs, dropped := es.pending, es.dropped
	es.pending, es.dropped = nil, 0
	es.mu.Unlock()
	if dropped > 0 {
		evs = append(evs, api.LogEvent{TS: s.now().UTC(), Kind: api.LogEventController, Ref: s.exportOwner(), Action: "WARN",
			Text: strconv.Itoa(dropped) + " controller log records dropped (more than 1000 between exports)",
			Key:  "dropped/" + strconv.FormatInt(s.now().UnixNano(), 10)})
	}
	if len(evs) == 0 {
		return nil
	}
	if err := s.insertEvents(ctx, c, evs); err != nil {
		es.mu.Lock()
		es.pending = append(evs, es.pending...)
		if n := len(es.pending) - controllerLogKeep; n > 0 {
			es.pending, es.dropped = es.pending[n:], es.dropped+n
		}
		es.mu.Unlock()
		return err
	}
	return nil
}

// controllerLogHandler passes records on and keeps the warn+ ones for the export.
type controllerLogHandler struct {
	slog.Handler
	s     *Server
	attrs []slog.Attr
}

func (h controllerLogHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn && h.s.logOn() {
		attrs := map[string]string{}
		for _, a := range h.attrs {
			attrs[a.Key] = a.Value.String()
		}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		e := api.LogEvent{TS: r.Time.UTC(), Kind: api.LogEventController, Ref: h.s.exportOwner(), Action: r.Level.String(),
			Text: r.Message, Attrs: attrs, Key: h.s.exportOwner() + "/" + strconv.FormatInt(r.Time.UnixNano(), 10) + "/" + r.Message}
		es := &h.s.export
		es.mu.Lock()
		if len(es.pending) >= controllerLogKeep {
			es.dropped++
		} else {
			es.pending = append(es.pending, e)
		}
		es.mu.Unlock()
	}
	return h.Handler.Handle(ctx, r)
}

func (h controllerLogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return controllerLogHandler{Handler: h.Handler.WithAttrs(as), s: h.s, attrs: append(append([]slog.Attr{}, h.attrs...), as...)}
}

func (h controllerLogHandler) WithGroup(name string) slog.Handler {
	return controllerLogHandler{Handler: h.Handler.WithGroup(name), s: h.s, attrs: h.attrs}
}
