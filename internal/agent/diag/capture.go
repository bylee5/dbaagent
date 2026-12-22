package diag

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Conn is an open connection to one engine: the trigger values and the engine's files.
type Conn interface {
	Values(ctx context.Context, triggers []api.DiagTrigger) (map[string]float64, error)
	Start(ctx context.Context, w *Writer, at time.Time)
	Tick(ctx context.Context, w *Writer, at time.Time)
	End(ctx context.Context, w *Writer, at time.Time)
	Close()
}

// Engine is one engine the agent watches.
type Engine struct {
	Name    string // api.EngineMySQL, api.EngineMongoDB
	Process string // mysqld, mongod
	// Ready says the agent manages the engine and nobody stopped it on purpose.
	Ready   func() bool
	Connect func(ctx context.Context) (Conn, error)
}

// Limits of a capture (docs/diag.md 5.4).
const (
	MinFreeBytes = 1 << 30   // free space the state directory needs, and 10 percent
	MaxRawBytes  = 200 << 20 // uncompressed files of one capture
	overtime     = 60 * time.Second
)

// Stop reasons recorded in DiagCapture.Stopped.
const (
	StoppedDisk = "disk"
	StoppedSize = "size"
)

// ErrBusy is returned when another capture is running.
var ErrBusy = errors.New("another diag capture is running")

// ErrDisk is returned when the state directory has too little free space.
var ErrDisk = errors.New("too little free space for a diag capture")

// Request is one capture.
type Request struct {
	Engine  *Engine
	Trigger string             // a trigger name, or api.DiagManualTrigger
	Values  map[string]float64 // the trigger values when it fired
	History []byte             // the trigger file
	RunTime time.Duration
	Options api.DiagOptions
	JobID   string
	Note    string
}

// Capturer takes captures, one at a time.
type Capturer struct {
	Env      api.Env // for meta.json
	Host     string
	StateDir string
	OS       OS
	Report   func(api.DiagCapture) // puts the capture in the outbox
	// Done is told the result of every capture: ok, failed, skipped_disk, skipped_limit.
	Done func(engine, trigger, result string, at time.Time)
	// Free returns the free and total bytes of a directory's file system; nil uses statfs.
	Free      func(dir string) (free, total uint64, err error)
	MaxBundle int64 // api.DiagMaxBundle when 0
	MaxRaw    int64 // MaxRawBytes when 0
	Loc       *time.Location
	Now       func() time.Time
	Tick      time.Duration // one second when 0 (tests make it shorter)
	Log       *slog.Logger

	once sync.Once
	sem  chan struct{}
}

func (c *Capturer) init() {
	c.once.Do(func() { c.sem = make(chan struct{}, 1) })
}

func (c *Capturer) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Capturer) loc() *time.Location {
	if c.Loc != nil {
		return c.Loc
	}
	return time.Local
}

func (c *Capturer) done(engine, trigger, result string) {
	if c.Done != nil {
		c.Done(engine, trigger, result, c.now())
	}
}

// TryCapture takes a capture unless one is running (the trigger loop).
func (c *Capturer) TryCapture(ctx context.Context, r Request) (api.DiagCapture, error) {
	c.init()
	select {
	case c.sem <- struct{}{}:
	default:
		return api.DiagCapture{}, ErrBusy
	}
	defer func() { <-c.sem }()
	return c.capture(ctx, r)
}

// Capture waits for a running capture to end, then takes one (the diag_capture job).
func (c *Capturer) Capture(ctx context.Context, r Request) (api.DiagCapture, error) {
	c.init()
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return api.DiagCapture{}, ctx.Err()
	}
	defer func() { <-c.sem }()
	return c.capture(ctx, r)
}

// enoughSpace checks the state directory: 1GiB and 10 percent free.
func (c *Capturer) enoughSpace(dir string) bool {
	free := c.Free
	if free == nil {
		free = func(d string) (uint64, uint64, error) {
			size, _, avail, err := statfs(d)
			return avail, size, err
		}
	}
	f, total, err := free(dir)
	if err != nil {
		return true // not measurable (non-Linux development builds)
	}
	return f >= MinFreeBytes && f*10 >= total
}

func newID(t time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

func (c *Capturer) capture(ctx context.Context, r Request) (api.DiagCapture, error) {
	eng := r.Engine.Name
	base := filepath.Join(c.StateDir, "diag")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return api.DiagCapture{}, err
	}
	if !c.enoughSpace(base) {
		c.done(eng, r.Trigger, "skipped_disk")
		return api.DiagCapture{}, ErrDisk
	}
	start := c.now()
	d := api.DiagCapture{ID: newID(start), Engine: eng, Trigger: r.Trigger, Values: r.Values, JobID: r.JobID,
		Note: r.Note, StartedAt: start.UTC()}
	work := filepath.Join(base, "work", d.ID)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return d, err
	}
	defer os.RemoveAll(work)
	prefix := start.In(c.loc()).Format("2006_01_02_15_04_05")
	maxRaw := c.MaxRaw
	if maxRaw <= 0 {
		maxRaw = MaxRawBytes
	}
	w := newWriter(work, prefix, maxRaw, c.loc())
	trig := r.History
	if len(trig) == 0 {
		trig = []byte("trigger: " + r.Trigger + "\n")
	}
	w.Append("trigger-"+r.Trigger, trig)

	ctx, cancel := context.WithTimeout(ctx, r.RunTime+overtime)
	defer cancel()
	conn, err := r.Engine.Connect(ctx)
	if err != nil {
		w.Fail(eng, fmt.Errorf("connect: %w", err)) // the server files are still worth having
	} else {
		defer conn.Close()
		conn.Start(ctx, w, start)
	}
	seconds := int(r.RunTime / time.Second)
	waitVM := c.OS.Start(ctx, w, start, r.Engine.Process, r.Options.Lsof, r.Options.Pmap, seconds)

	tick := c.Tick
	if tick <= 0 {
		tick = time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	end := start.Add(r.RunTime)
loop:
	for {
		at := c.now()
		var wg sync.WaitGroup
		if conn != nil {
			wg.Add(1)
			go func() { defer wg.Done(); conn.Tick(ctx, w, at) }()
		}
		c.OS.Tick(w, at)
		wg.Wait()
		switch {
		case w.Full():
			d.Stopped = StoppedSize
			break loop
		case !c.enoughSpace(base):
			d.Stopped = StoppedDisk
			break loop
		case !c.now().Before(end) || ctx.Err() != nil:
			break loop
		}
		select {
		case <-ctx.Done():
			break loop
		case <-t.C:
		}
	}
	if conn != nil && ctx.Err() == nil {
		conn.End(ctx, w, c.now())
	}
	waitVM()
	d.FinishedAt = c.now().UTC()
	if errors.Is(ctx.Err(), context.Canceled) {
		return d, ctx.Err() // the agent is stopping
	}
	d.Errors = w.Errors()
	if err := c.bundle(&d, work, prefix); err != nil {
		d.Status, d.Message = api.DiagFailed, err.Error()
		d.Data, d.Files = nil, nil
	} else {
		d.Status = api.DiagOK
	}
	if c.Report != nil {
		c.Report(d)
	}
	c.done(eng, r.Trigger, d.Status)
	if c.Log != nil {
		c.Log.Info("diag capture", "id", d.ID, "engine", eng, "trigger", r.Trigger, "status", d.Status,
			"bytes", d.Size, "files", len(d.Files), "stopped", d.Stopped, "errors", len(d.Errors))
	}
	return d, nil
}

// meta is <prefix>-meta.json.
type meta struct {
	ID         string             `json:"id"`
	Env        api.Env            `json:"env,omitempty"`
	Host       string             `json:"host,omitempty"`
	Engine     string             `json:"engine"`
	Trigger    string             `json:"trigger"`
	Values     map[string]float64 `json:"values,omitempty"`
	JobID      string             `json:"job_id,omitempty"`
	Note       string             `json:"note,omitempty"`
	StartedAt  time.Time          `json:"started_at"`
	FinishedAt time.Time          `json:"finished_at"`
	Stopped    string             `json:"stopped,omitempty"`
	Dropped    []string           `json:"dropped,omitempty"`
	Files      []api.DiagFile     `json:"files"`
	Errors     []string           `json:"errors,omitempty"`
}

// keepFiles are never dropped to fit the bundle limit.
func keepFile(kind string) bool {
	return kind == "meta.json" || kind == "output" || strings.HasPrefix(kind, "trigger-")
}

// bundle packs the work directory into d.Data. Over the limit, the largest files go first
// (they are the ones collected every second) and are listed in Dropped.
func (c *Capturer) bundle(d *api.DiagCapture, work, prefix string) error {
	limit := c.MaxBundle
	if limit <= 0 {
		limit = api.DiagMaxBundle
	}
	ents, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	type file struct {
		name string
		size int64
	}
	var all []file
	for _, e := range ents {
		if e.Name() == prefix+"-meta.json" || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		all = append(all, file{e.Name(), fi.Size()})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	dropped := map[string]bool{}
	for {
		d.Files, d.Dropped = nil, nil
		for _, f := range all {
			if dropped[f.name] {
				d.Dropped = append(d.Dropped, f.name)
			} else {
				d.Files = append(d.Files, api.DiagFile{Name: f.name, Size: f.size})
			}
		}
		m := meta{ID: d.ID, Env: c.Env, Host: c.Host, Engine: d.Engine, Trigger: d.Trigger, Values: d.Values, JobID: d.JobID, Note: d.Note,
			StartedAt: d.StartedAt, FinishedAt: d.FinishedAt, Stopped: d.Stopped, Dropped: d.Dropped, Files: d.Files, Errors: d.Errors}
		mb, _ := json.MarshalIndent(m, "", "  ")
		metaName := prefix + "-meta.json"
		data, err := pack(work, d.Files, metaName, mb)
		if err != nil {
			return err
		}
		if int64(len(data)) <= limit {
			d.Files = append(d.Files, api.DiagFile{Name: metaName, Size: int64(len(mb))})
			sum := sha256.Sum256(data)
			d.Data, d.Size, d.SHA256 = data, int64(len(data)), hex.EncodeToString(sum[:])
			return nil
		}
		// drop the largest file that may go
		best := -1
		for i, f := range all {
			kind := strings.TrimPrefix(f.name, prefix+"-")
			if dropped[f.name] || keepFile(kind) {
				continue
			}
			if best < 0 || f.size > all[best].size {
				best = i
			}
		}
		if best < 0 {
			return fmt.Errorf("bundle of %d bytes is over %d even with every large file left out", len(data), limit)
		}
		dropped[all[best].name] = true
	}
}

// pack writes the files and meta.json as a tar.gz.
func pack(dir string, fs []api.DiagFile, metaName string, meta []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	add := func(name string, b []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), ModTime: time.Now(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(b)
		return err
	}
	for _, f := range fs {
		b, err := os.ReadFile(filepath.Join(dir, f.Name))
		if err != nil {
			return nil, err
		}
		if err := add(f.Name, b); err != nil {
			return nil, err
		}
	}
	if err := add(metaName, meta); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
