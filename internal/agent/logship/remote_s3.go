package logship

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
	"github.com/bylee5/dbaagent/internal/s3store"
)

var jsonUnmarshal = json.Unmarshal

// s3API is the part of a bucket the collector reads (7.1).
type s3API interface {
	ListPage(ctx context.Context, prefix, startAfter string) ([]s3store.Object, string, error)
	Prefixes(ctx context.Context, prefix string) ([]string, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

func defaultS3(ctx context.Context, cfg s3store.Config) (s3API, error) { return s3store.New(ctx, cfg) }

const (
	s3PerRound = 100  // objects a round (7.1)
	s3DoneKeep = 1000 // finished keys remembered with their ETag (7.1)
)

// s3Cursor is an S3 stream's position (7.1): the largest finished key, the recently finished keys
// with their ETag, and the object being read with the offset of the next record.
type s3Cursor struct {
	Last string            `json:"last,omitempty"`
	Done map[string]string `json:"done,omitempty"`
	Key  string            `json:"key,omitempty"`
	ETag string            `json:"etag,omitempty"`
	Off  int64             `json:"off,omitempty"`
}

// s3Reader reads the objects under one prefix into a stream.
type s3Reader struct {
	r        *sourceRunner
	b        s3API
	prefix   string
	format   string
	encoding string
	// parse returns the parser of a key; nil skips the object.
	parse func(key string) logparse.Parser
	// binlog, when set, makes the reader summarize binlog objects instead (3.5.2).
	binlog func(key string) *logparse.BinlogSummary
	// keepDone bounds Done; upload keys are by date, so a day back is enough (7.1).
	parser *switchParser
}

var reKeyDate = regexp.MustCompile(`/(\d{4})/(\d\d)/(\d\d)/`)

// lookback is where listing starts again: a day before the last key's date, else its directory.
func lookback(last string) string {
	if last == "" {
		return ""
	}
	if m := reKeyDate.FindStringSubmatchIndex(last); m != nil {
		d, err := time.Parse("2006/01/02", last[m[2]:m[3]]+"/"+last[m[4]:m[5]]+"/"+last[m[6]:m[7]])
		if err == nil {
			return last[:m[0]] + "/" + d.AddDate(0, 0, -1).Format("2006/01/02") + "/"
		}
	}
	if i := strings.LastIndexByte(last, '/'); i >= 0 {
		return last[:i+1]
	}
	return ""
}

func (sr *s3Reader) round(ctx context.Context, st *stream) (bool, error) {
	now := sr.r.rm.m.o.now()
	var cur s3Cursor
	first := len(st.getCursor()) == 0
	if !first {
		_ = jsonUnmarshal(st.getCursor(), &cur)
	}
	if cur.Done == nil {
		cur.Done = map[string]string{}
	}
	after := lookback(cur.Last)
	if after != "" && after <= sr.prefix {
		after = ""
	}
	start := sr.r.startTime()
	perRound := s3PerRound
	if sr.r.rm.dry {
		perRound = checkObjects
	}
	var todo []s3store.Object
	for len(todo) < perRound {
		objs, next, err := sr.b.ListPage(ctx, sr.prefix, after)
		if err != nil {
			return false, err
		}
		for _, o := range objs {
			if cur.Done[o.Key] == o.ETag {
				continue
			}
			if first && o.LastModified.Before(start) {
				// a new stream begins now (or backfill_hours back): older files are done
				cur.Done[o.Key] = o.ETag
				if o.Key > cur.Last {
					cur.Last = o.Key
				}
				continue
			}
			if !first && sr.r.src.StartAt != nil && o.LastModified.Before(*sr.r.src.StartAt) {
				continue
			}
			todo = append(todo, o)
		}
		if next == "" {
			break
		}
		after = next
	}
	if len(todo) > perRound {
		todo = todo[:perRound]
	}
	if first {
		trimDone(&cur)
		st.setCursor(cur, now)
	}
	for _, o := range todo {
		if err := sr.readObject(ctx, st, &cur, o); err != nil {
			return false, err
		}
		cur.Done[o.Key], cur.Key, cur.ETag, cur.Off = o.ETag, "", "", 0
		if o.Key > cur.Last {
			cur.Last = o.Key
		}
		trimDone(&cur)
		st.setCursor(cur, sr.r.rm.m.o.now())
	}
	return len(todo) == 0, nil
}

// trimDone keeps the newest s3DoneKeep finished keys.
func trimDone(c *s3Cursor) {
	if len(c.Done) <= s3DoneKeep {
		return
	}
	keys := make([]string, 0, len(c.Done))
	for k := range c.Done {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys[:len(keys)-s3DoneKeep] {
		delete(c.Done, k)
	}
}

// readObject streams one object through its framer, saving the offset after every send.
func (sr *s3Reader) readObject(ctx context.Context, st *stream, cur *s3Cursor, o s3store.Object) error {
	if sr.binlog != nil {
		return sr.readBinlogObject(ctx, st, o)
	}
	p := sr.parse(o.Key)
	if p == nil {
		return nil
	}
	sr.parser.cur = p
	st.ship.parser = sr.parser
	resume := int64(0)
	if cur.Key == o.Key && cur.ETag == o.ETag {
		resume = cur.Off
	}
	rc, err := sr.b.Open(ctx, o.Key)
	if err != nil {
		return err
	}
	defer rc.Close()
	text, closeFn, err := decodeObject(o.Key, rc, sr.encoding)
	if err != nil {
		// not a format this reader can open: counted, never retried (7.1)
		sr.r.rm.m.met.lines.WithLabelValues(st.key, "parse_failed").Inc()
		sr.r.rm.log.Warn("log object skipped", "source", st.key, "key", o.Key, "err", err)
		return nil
	}
	defer closeFn()
	fr := logparse.NewFramer(sr.format)
	emit := func(f logparse.Frame) error {
		if f.Offset < resume {
			return nil // sent before a restart
		}
		st.ship.add(ctx, logparse.Record{Key: o.Key + ":" + fmt.Sprint(f.Offset), Text: f.Text, Time: o.LastModified,
			Truncated: f.Truncated})
		if st.ship.full() {
			if err := st.ship.flush(ctx); err != nil {
				return err
			}
			cur.Key, cur.ETag = o.Key, o.ETag
			cur.Off = f.Offset + int64(len(f.Text)) + 1
			if fr.Pending() {
				cur.Off = fr.PendingOffset()
			}
			st.setCursor(*cur, sr.r.rm.m.o.now())
		}
		return nil
	}
	br := bufio.NewReaderSize(text, 64<<10)
	var off int64
	for {
		line, err := readLine(br)
		if len(line) > 0 || err == nil {
			n := int64(len(line))
			if f, ok := fr.Push(strings.TrimRight(string(line), "\r\n"), off); ok {
				if e := emit(f); e != nil {
					return e
				}
			}
			off += n
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", o.Key, err)
		}
	}
	if f, ok := fr.Flush(); ok {
		if err := emit(f); err != nil {
			return err
		}
	}
	return st.ship.flush(ctx)
}

// readLine reads one line with its newline; a line over the record cap is cut (the rest skipped).
func readLine(br *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(out) < logparse.MaxRecord {
			out = append(out, part...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return out, err
		}
	}
}

// decodeObject opens .gz and .zst objects and turns the text into UTF-8 by its BOM, else enc
// (3.5 encoding rule).
func decodeObject(key string, r io.Reader, enc string) (io.Reader, func(), error) {
	r, closeFn, err := decompress(key, r)
	if err != nil {
		return nil, nil, err
	}
	var fallback encoding.Encoding = unicode.UTF8
	switch strings.ToLower(enc) {
	case "utf-16le":
		fallback = unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)
	case "utf-16be":
		fallback = unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM)
	}
	return transform.NewReader(r, unicode.BOMOverride(fallback.NewDecoder())), closeFn, nil
}

// decompress opens .gz and .zst objects; other compressions are refused (7.1).
func decompress(key string, r io.Reader) (io.Reader, func(), error) {
	closeFn := func() {}
	switch {
	case strings.HasSuffix(key, ".gz"):
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, nil, err
		}
		r, closeFn = zr, func() { _ = zr.Close() }
	case strings.HasSuffix(key, ".zst"):
		zr, err := zstd.NewReader(r)
		if err != nil {
			return nil, nil, err
		}
		r, closeFn = zr, zr.Close
	case strings.HasSuffix(key, ".zip"), strings.HasSuffix(key, ".bz2"), strings.HasSuffix(key, ".xz"):
		return nil, nil, fmt.Errorf("compression of %s not read (.gz and .zst only)", key)
	}
	return r, closeFn, nil
}

// readBinlogObject summarizes an uploaded binlog file (3.5.2, L3). An object is read whole: a
// restart reads it again, and the rows keep their row_id (summary rows carry the key).
func (sr *s3Reader) readBinlogObject(ctx context.Context, st *stream, o s3store.Object) error {
	rc, err := sr.b.Open(ctx, o.Key)
	if err != nil {
		return err
	}
	defer rc.Close()
	r, closeFn, err := decompress(o.Key, rc)
	if err != nil {
		sr.r.rm.met.lines.WithLabelValues(st.key, "parse_failed").Inc()
		sr.r.rm.log.Warn("log object skipped", "source", st.key, "key", o.Key, "err", err)
		return nil
	}
	defer closeFn()
	br := bufio.NewReaderSize(r, 256<<10)
	magic := make([]byte, 4)
	if _, err := io.ReadFull(br, magic); err != nil || string(magic) != "\xfebin" {
		sr.r.rm.met.lines.WithLabelValues(st.key, "parse_failed").Inc()
		sr.r.rm.log.Warn("log object is not a binlog file", "source", st.key, "key", o.Key)
		return nil
	}
	sum := sr.binlog(o.Key)
	name := path.Base(o.Key)
	p := newBinlogParser()
	err = p.ParseReader(br, func(ev *replication.BinlogEvent) error {
		start := int64(ev.Header.LogPos) - int64(ev.Header.EventSize)
		st.ship.addRows(ctx, sum.Add(ev, logparse.BinlogPos{File: name, Off: start}))
		if st.ship.full() {
			return st.ship.flush(ctx)
		}
		return nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		// an object cut in the middle of an event (uploaded while written): what came before counts
		sr.r.rm.log.Warn("binlog object read to an error", "source", st.key, "key", o.Key, "err", err)
	}
	st.ship.addRows(ctx, sum.CloseMinutes(sr.r.rm.m.o.now(), true))
	return st.ship.flush(ctx)
}

func (r *sourceRunner) bucket(ctx context.Context, bucket, region, endpoint, prefix string) (s3API, error) {
	cfg := s3store.Config{Bucket: bucket, Region: region, Endpoint: endpoint}
	if bucket == "" {
		cfg = r.rm.deps.backup
		if cfg.Bucket == "" {
			return nil, errors.New("no bucket: the source names none and agent.yaml has no backup.bucket")
		}
		if region != "" {
			cfg.Region = region
		}
		if endpoint != "" {
			cfg.Endpoint = endpoint
		}
	}
	cfg.Prefix = prefix
	return r.rm.deps.s3(ctx, cfg)
}

// discoverS3 makes the one stream of an s3 source; the host of each key comes from host_from.
func (r *sourceRunner) discoverS3(ctx context.Context) (map[string]*stream, error) {
	l := r.src.Location
	b, err := r.bucket(ctx, l.Bucket, l.Region, l.Endpoint, "")
	if err != nil {
		return nil, err
	}
	re, err := regexp.Compile(r.src.HostFrom)
	if err != nil {
		return nil, err
	}
	hi := re.SubexpIndex("host")
	plan := r.rm.remotePlan()
	key := api.LogSourceKey(api.LogKindS3, r.src.Name)
	parsers := map[string]logparse.Parser{}
	sr := &s3Reader{r: r, b: b, prefix: l.Prefix, format: r.src.Format, encoding: r.src.Encoding, parser: &switchParser{}}
	sr.parse = func(k string) logparse.Parser {
		m := re.FindStringSubmatch(k)
		if m == nil || m[hi] == "" {
			return nil
		}
		host := strings.ToLower(m[hi])
		if p, ok := parsers[host]; ok {
			return p
		}
		_, managed := managedHost(plan, host)
		var p logparse.Parser
		if !(managed && r.src.SkipManaged) {
			p, _ = parserFor(r.src.Env, host, "", key, r.src.Format, "", managed, nil)
		}
		parsers[host] = p
		return p
	}
	st := r.newStream(key, r.src.Env, sr.parser, r.interval(s3DefaultEvery), sr.round)
	st.sig = key
	return map[string]*stream{key: st}, nil
}

// uploadTypes are the log types of the upload layout and their format and engine (3.5.2).
var uploadTypes = map[string][2]string{
	"mysql_slow":    {logparse.FormatMySQLSlow, api.EngineMySQL},
	"mysql_error":   {logparse.FormatMySQLError, api.EngineMySQL},
	"mysql_general": {logparse.FormatMySQLGeneral, api.EngineMySQL},
	"mysql_audit":   {logparse.FormatMySQLAudit, api.EngineMySQL},
	"mysql_binlog":  {logparse.FormatMySQLBinlog, api.EngineMySQL},
	"mongod":        {logparse.FormatMongod, api.EngineMongoDB},
	"postgresql":    {logparse.FormatPostgreSQL, api.EnginePostgreSQL},
	"mssql_error":   {logparse.FormatMSSQLError, api.EngineMSSQL},
	"mssql_agent":   {logparse.FormatMSSQLAgent, api.EngineMSSQL},
	"mssql_audit":   {logparse.FormatMSSQLAudit, api.EngineMSSQL},
	"os_messages":   {logparse.FormatSyslog, ""},
	"windows_event": {logparse.FormatWindowsXML, ""},
}

// discoverUpload walks backups/<env>/<host>/logs/<type>/ (3.5.2): one stream per host and type.
func (r *sourceRunner) discoverUpload(ctx context.Context) (map[string]*stream, error) {
	l := r.src.Location
	b, err := r.bucket(ctx, l.Bucket, l.Region, l.Endpoint, "")
	if err != nil {
		return nil, err
	}
	plan := r.rm.remotePlan()
	out := map[string]*stream{}
	found := map[string]uploadHost{}
	for _, env := range []api.Env{api.EnvProd, api.EnvStg, api.EnvDev} {
		hosts, err := b.Prefixes(ctx, "backups/"+string(env)+"/")
		if err != nil {
			return nil, err
		}
		for _, hp := range hosts {
			host := strings.TrimSuffix(strings.TrimPrefix(hp, "backups/"+string(env)+"/"), "/")
			types, err := b.Prefixes(ctx, hp+"logs/")
			if err != nil {
				return nil, err
			}
			for _, tp := range types {
				typ := strings.TrimSuffix(strings.TrimPrefix(tp, hp+"logs/"), "/")
				key := api.LogSourceKey(api.LogKindUpload, r.src.Name, string(env), host, typ)
				ft, known := uploadTypes[typ]
				if !known {
					out[key] = r.reportOnly(key, env, api.LogStateWaiting, "unknown log type "+typ+" (3.5.2)")
					continue
				}
				format, engine := ft[0], ft[1]
				if engine != "" {
					found[strings.ToLower(host)] = uploadHost{env: env, engine: engine}
				}
				switch format {
				case logparse.FormatMSSQLAudit:
					out[key] = r.reportOnly(key, env, api.LogStateWaiting, ".sqlaudit is binary: RDS audit is read through SQL (LA31)")
					continue
				}
				mh, managed := managedHost(plan, host)
				if managed && mh.Env != env {
					out[key] = r.reportOnly(key, env, api.LogStateWaiting, fmt.Sprintf("%s has a dba-agent in %s, the key says %s", host, mh.Env, env))
					continue
				}
				if managed && r.src.SkipManaged {
					if ls := localSourceOf(format, engine); ls != "" && contains(mh.Sources, ls) {
						out[key] = r.reportOnly(key, env, api.LogStateSkipped, "read locally by its dba-agent ("+ls+")")
						continue
					}
				}
				if format == logparse.FormatMySQLBinlog {
					src, lhost := api.LogSourceKey(api.LogKindUpload, r.src.Name, typ), strings.ToLower(host)
					sr := &s3Reader{r: r, b: b, prefix: tp, format: format, parser: &switchParser{},
						binlog: func(k string) *logparse.BinlogSummary {
							return &logparse.BinlogSummary{Env: string(env), Host: lhost, Source: src, Managed: managed, Key: k}
						}}
					st := r.newStream(key, env, nil, r.interval(s3DefaultEvery), sr.round)
					st.sig = fmt.Sprint(format, managed)
					out[key] = st
					continue
				}
				enc, pgPrefix := r.src.Encoding, ""
				if h, ok := hostMapOf(plan, host); ok {
					if h.Encoding != "" {
						enc = h.Encoding
					}
					pgPrefix = h.PGPrefix
				}
				name := api.LogSourceKey(api.LogKindUpload, r.src.Name, typ)
				p, err := parserFor(env, strings.ToLower(host), engine, name, format, pgPrefix, managed, nil)
				if err != nil {
					out[key] = r.reportOnly(key, env, api.LogStateStopped, err.Error())
					continue
				}
				sr := &s3Reader{r: r, b: b, prefix: tp, format: format, encoding: enc, parser: &switchParser{},
					parse: func(string) logparse.Parser { return p }}
				st := r.newStream(key, env, sr.parser, r.interval(s3DefaultEvery), sr.round)
				st.sig = fmt.Sprint(format, enc, pgPrefix, managed)
				out[key] = st
			}
		}
	}
	r.rm.mu.Lock()
	for h, u := range found {
		r.rm.uploads[h] = u
	}
	r.rm.mu.Unlock()
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
