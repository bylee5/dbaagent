package logship

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// cwAPI is the part of CloudWatch Logs the collector calls (7.2, IAM 7.4).
type cwAPI interface {
	FilterLogEvents(ctx context.Context, in *cloudwatchlogs.FilterLogEventsInput, opts ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.FilterLogEventsOutput, error)
	DescribeLogGroups(ctx context.Context, in *cloudwatchlogs.DescribeLogGroupsInput, opts ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogGroupsOutput, error)
	// DescribeLogStreams: log_source_browse only (browse.go)
	DescribeLogStreams(ctx context.Context, in *cloudwatchlogs.DescribeLogStreamsInput, opts ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogStreamsOutput, error)
}

func defaultCW(cfg aws.Config, endpoint string) cwAPI {
	return cloudwatchlogs.NewFromConfig(cfg, func(o *cloudwatchlogs.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
}

func (r *sourceRunner) cwClient(ctx context.Context) (cwAPI, error) {
	cfg, err := r.awsConfig(ctx)
	if err != nil {
		return nil, err
	}
	return r.rm.deps.cw(cfg, r.src.Location.Endpoint), nil
}

// listGroups lists log group names under prefix.
func (r *sourceRunner) listGroups(ctx context.Context, c cwAPI, prefix string) ([]string, error) {
	var out []string
	in := &cloudwatchlogs.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String(prefix)}
	for {
		if err := r.rm.cwRL.wait(ctx); err != nil {
			return nil, err
		}
		page, err := c.DescribeLogGroups(ctx, in)
		if err != nil {
			return nil, err
		}
		for _, g := range page.LogGroups {
			out = append(out, aws.ToString(g.LogGroupName))
		}
		if aws.ToString(page.NextToken) == "" {
			return out, nil
		}
		in.NextToken = page.NextToken
	}
}

// cwCursor is a CloudWatch stream's position: the time of the newest event sent, or of the
// oldest event of a record still open (7.2).
type cwCursor struct {
	TS int64 `json:"ts"` // ms
}

// cwReader reads one group (or one stream prefix of it) into a stream.
type cwReader struct {
	r      *sourceRunner
	c      cwAPI
	group  string
	prefix string // log stream name prefix
	format string
	// parse turns a log stream name into its parser; nil skips the stream's events.
	parse func(logStream string) logparse.Parser

	seen   map[string]int64 // eventId → time, for the lookback window
	open   map[string]*cwOpen
	parser *switchParser
}

// cwOpen is a record being stitched from one log stream's events (3.5 reading rules).
type cwOpen struct {
	fr    *logparse.Framer
	first map[int64]cwEvent // framer offset → its event
	seq   int64
	last  int64 // ms of the newest event pushed
}

type cwEvent struct {
	id string
	ts int64
}

// switchParser sends each record to the parser of its log stream.
type switchParser struct {
	cur logparse.Parser
}

func (p *switchParser) Parse(rec logparse.Record) ([]logparse.Row, bool) { return p.cur.Parse(rec) }

func newCWReader(r *sourceRunner, c cwAPI, group, prefix, format string, parse func(string) logparse.Parser) *cwReader {
	return &cwReader{r: r, c: c, group: group, prefix: prefix, format: format, parse: parse, seen: map[string]int64{},
		open: map[string]*cwOpen{}, parser: &switchParser{}}
}

// round reads the events since the position (minus the lookback) and sends them.
func (cr *cwReader) round(ctx context.Context, st *stream) (bool, error) {
	now := cr.r.rm.m.o.now()
	var cur cwCursor
	if b := st.getCursor(); len(b) > 0 {
		_ = jsonUnmarshal(b, &cur)
	}
	if cur.TS == 0 {
		cur.TS = cr.r.startTime().UnixMilli()
	}
	in := &cloudwatchlogs.FilterLogEventsInput{LogGroupName: aws.String(cr.group), StartTime: aws.Int64(cur.TS - cwLookback.Milliseconds()),
		EndTime: aws.Int64(now.UnixMilli())}
	if cr.prefix != "" {
		in.LogStreamNamePrefix = aws.String(cr.prefix)
	}
	fresh := 0
	sent := cur.TS
	for {
		if err := cr.r.rm.cwRL.wait(ctx); err != nil {
			return false, err
		}
		page, err := cr.c.FilterLogEvents(ctx, in)
		if err != nil {
			return false, err
		}
		evs := page.Events
		sort.SliceStable(evs, func(i, j int) bool { return aws.ToInt64(evs[i].Timestamp) < aws.ToInt64(evs[j].Timestamp) })
		for _, ev := range evs {
			id, ts := aws.ToString(ev.EventId), aws.ToInt64(ev.Timestamp)
			if _, ok := cr.seen[id]; ok || id == "" {
				continue
			}
			cr.seen[id] = ts
			fresh++
			if ts > sent {
				sent = ts
			}
			if err := cr.push(ctx, st, aws.ToString(ev.LogStreamName), id, ts, aws.ToString(ev.Message)); err != nil {
				return false, err
			}
		}
		if aws.ToString(page.NextToken) == "" {
			break
		}
		in.NextToken = page.NextToken
	}
	// close records whose stream has been quiet (4.2: the last record ends after idleFlush)
	quiet := now.Add(-idleFlush).UnixMilli()
	for name, o := range cr.open {
		if o.last < quiet {
			if fr, ok := o.fr.Flush(); ok {
				cr.emit(ctx, st, name, o, fr)
			}
		}
	}
	if err := st.ship.flush(ctx); err != nil {
		return false, err
	}
	pos := sent
	for _, o := range cr.open {
		if o.fr.Pending() {
			if e, ok := o.first[o.fr.PendingOffset()]; ok && e.ts < pos {
				pos = e.ts
			}
		}
	}
	if pos != cur.TS || len(st.getCursor()) == 0 {
		st.setCursor(cwCursor{TS: pos}, now)
	}
	for id, ts := range cr.seen {
		if ts < pos-cwLookback.Milliseconds()-time.Minute.Milliseconds() {
			delete(cr.seen, id)
		}
	}
	return fresh == 0, nil
}

// push adds one event to its log stream's framer and ships a record it completes.
func (cr *cwReader) push(ctx context.Context, st *stream, logStream, id string, ts int64, msg string) error {
	o := cr.open[logStream]
	if o == nil {
		o = &cwOpen{fr: logparse.NewFramer(cr.format), first: map[int64]cwEvent{}}
		cr.open[logStream] = o
	}
	o.seq++
	o.first[o.seq] = cwEvent{id: id, ts: ts}
	if ts > o.last {
		o.last = ts
	}
	if fr, ok := o.fr.Push(strings.TrimRight(msg, "\r\n"), o.seq); ok {
		cr.emit(ctx, st, logStream, o, fr)
	}
	// forget the offsets of lines inside records already shipped
	if len(o.first) > 4096 {
		keep := o.fr.PendingOffset()
		for k := range o.first {
			if k < keep {
				delete(o.first, k)
			}
		}
	}
	if st.ship.full() || st.ship.due() {
		return st.ship.flush(ctx)
	}
	return nil
}

func (cr *cwReader) emit(ctx context.Context, st *stream, logStream string, o *cwOpen, fr logparse.Frame) {
	e := o.first[fr.Offset]
	for k := range o.first {
		if k <= fr.Offset {
			delete(o.first, k)
		}
	}
	p := cr.parse(logStream)
	if p == nil {
		return
	}
	cr.parser.cur = p
	st.ship.parser = cr.parser
	// row_id: source name and the record's first eventId (6.3)
	st.ship.add(ctx, logparse.Record{Key: e.id, Text: fr.Text, Time: time.UnixMilli(e.ts).UTC(), Truncated: fr.Truncated})
}

// discoverCW makes the streams of a cloudwatch source: its groups, or the groups under its
// prefix. The host comes from host_from over the log stream name, or over the group name with
// host_by group.
func (r *sourceRunner) discoverCW(ctx context.Context) (map[string]*stream, error) {
	c, err := r.cwClient(ctx)
	if err != nil {
		return nil, err
	}
	groups := r.src.Location.Groups
	if r.src.Location.GroupPrefix != "" {
		if groups, err = r.listGroups(ctx, c, r.src.Location.GroupPrefix); err != nil {
			return nil, err
		}
	}
	re, err := regexp.Compile(r.src.HostFrom)
	if err != nil {
		return nil, err
	}
	hi := re.SubexpIndex("host")
	byGroup := r.src.HostBy == api.LogHostByGroup
	plan := r.rm.remotePlan()
	out := map[string]*stream{}
	for _, g := range groups {
		key := api.LogSourceKey(api.LogKindCloudWatch, r.src.Name, strings.TrimPrefix(g, "/"))
		name := api.LogSourceKey(api.LogKindCloudWatch, r.src.Name)
		groupHost := ""
		if m := re.FindStringSubmatch(g); byGroup && m != nil {
			groupHost = strings.ToLower(m[hi])
		}
		// parsers by host; by log stream when the host is the group's (attrs.log_stream differs)
		parsers := map[string]logparse.Parser{}
		cr := newCWReader(r, c, g, r.src.Location.StreamPrefix, r.src.Format, func(ls string) logparse.Parser {
			host, pk := groupHost, ls
			var attrs map[string]string
			if byGroup {
				attrs = map[string]string{"log_stream": ls}
			} else {
				if m := re.FindStringSubmatch(ls); m != nil {
					host = strings.ToLower(m[hi])
				}
				pk = host
			}
			if host == "" {
				return nil
			}
			if p, ok := parsers[pk]; ok {
				return p
			}
			managed := false
			if _, ok := managedHost(plan, host); ok {
				managed = true
				if r.src.SkipManaged {
					parsers[pk] = nil
					return nil
				}
			}
			p, err := parserFor(r.src.Env, host, "", name, r.src.Format, "", managed, attrs)
			if err != nil {
				r.rm.log.Warn("log parser", "source", key, "err", err)
			}
			parsers[pk] = p
			return p
		})
		st := r.newStream(key, r.src.Env, cr.parser, r.interval(cwDefaultEvery), cr.round)
		st.idleMax = cwIdleMax
		st.sig = g
		out[key] = st
	}
	return out, nil
}
