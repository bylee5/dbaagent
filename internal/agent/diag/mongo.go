package diag

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bylee5/dbaagent/internal/api"
)

// Mongo opens the trigger and collector connections of a MongoDB server as dba_admin.
type Mongo struct {
	Open func() (*mongo.Client, error)
}

// Connect opens a client and checks it answers.
func (m Mongo) Connect(ctx context.Context) (Conn, error) {
	cl, err := m.Open()
	if err != nil {
		return nil, err
	}
	c, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	if err := cl.Ping(c, nil); err != nil {
		_ = cl.Disconnect(context.Background())
		return nil, err
	}
	return &mongoConn{cl: cl}, nil
}

type mongoConn struct {
	cl *mongo.Client
}

func (c *mongoConn) Close() { _ = c.cl.Disconnect(context.Background()) }

// heavySections are serverStatus sections the trigger check leaves out unless a trigger reads
// them: a full serverStatus is about 160KB (docs/diag.md 2).
var heavySections = []string{"wiredTiger", "metrics", "tcmalloc", "locks", "queues", "incrementalRollout",
	"searchTaskExecutorMetrics", "repl", "transactions", "opLatencies", "opWorkingTime", "catalogStats",
	"collectionCatalog", "indexStats", "querySettings", "readConcernCounters", "readPreferenceCounters"}

func (c *mongoConn) command(ctx context.Context, cmd bson.D) (bson.D, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var out bson.D
	err := c.cl.Database("admin").RunCommand(ctx, cmd).Decode(&out)
	return out, err
}

// Values reads the serverStatus paths of the triggers.
func (c *mongoConn) Values(ctx context.Context, triggers []api.DiagTrigger) (map[string]float64, error) {
	need := map[string]bool{}
	for _, t := range triggers {
		if t.Source == api.DiagSourceServerStatus {
			need[strings.SplitN(t.Var, ".", 2)[0]] = true
		}
	}
	out := map[string]float64{}
	if len(need) == 0 {
		return out, nil
	}
	cmd := bson.D{{Key: "serverStatus", Value: 1}}
	for _, s := range heavySections {
		if !need[s] {
			cmd = append(cmd, bson.E{Key: s, Value: 0})
		}
	}
	doc, err := c.command(ctx, cmd)
	if err != nil {
		return nil, err
	}
	for _, t := range triggers {
		if t.Source != api.DiagSourceServerStatus {
			continue
		}
		if v, ok := lookup(doc, t.Var); ok {
			out[t.Name] = v
		}
	}
	return out, nil
}

// lookup finds a dotted path; a key may itself hold spaces or dots, so the longest key that
// matches the start of the path wins.
func lookup(v any, path string) (float64, bool) {
	for depth := 0; depth < 32; depth++ {
		d, ok := v.(bson.D)
		if !ok {
			return number(v)
		}
		best := -1
		for i, e := range d {
			if (path == e.Key || strings.HasPrefix(path, e.Key+".")) && (best < 0 || len(e.Key) > len(d[best].Key)) {
				best = i
			}
		}
		if best < 0 {
			return 0, false
		}
		if path == d[best].Key {
			return number(d[best].Value)
		}
		path = strings.TrimPrefix(path, d[best].Key+".")
		v = d[best].Value
	}
	return 0, false
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case bson.DateTime:
		return float64(x) / 1000, true
	}
	return 0, false
}

// ejson writes a document as one line of relaxed Extended JSON.
func ejson(v any) ([]byte, error) {
	b, err := bson.MarshalExtJSON(v, false, false)
	if err != nil {
		return nil, err
	}
	return bytes.ReplaceAll(b, []byte("\n"), []byte(" ")), nil
}

func (c *mongoConn) page(ctx context.Context, w *Writer, kind string, at time.Time, cmd bson.D, mask bool) {
	doc, err := c.command(ctx, cmd)
	if err != nil {
		w.Fail(kind, err)
		return
	}
	if mask {
		doc = maskDoc(doc)
	}
	b, err := ejson(doc)
	if err != nil {
		w.Fail(kind, err)
		return
	}
	w.Page(kind, at, b)
}

// Start collects the files taken once at the start.
func (c *mongoConn) Start(ctx context.Context, w *Writer, at time.Time) {
	c.page(ctx, w, "buildinfo", at, bson.D{{Key: "buildInfo", Value: 1}}, false)
	c.page(ctx, w, "hostinfo", at, bson.D{{Key: "hostInfo", Value: 1}}, false)
	c.page(ctx, w, "cmdline", at, bson.D{{Key: "getCmdLineOpts", Value: 1}}, true)
	c.replStatus(ctx, w, at)
}

// End collects the files taken once at the end.
func (c *mongoConn) End(ctx context.Context, w *Writer, at time.Time) { c.replStatus(ctx, w, at) }

func (c *mongoConn) replStatus(ctx context.Context, w *Writer, at time.Time) {
	doc, err := c.command(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}})
	if err != nil {
		if strings.Contains(err.Error(), "NoReplicationEnabled") || strings.Contains(err.Error(), "not running with --replSet") {
			return
		}
		w.Fail("rs-status", err)
		return
	}
	if b, err := ejson(doc); err == nil {
		w.Page("rs-status", at, b)
	}
}

// Tick collects the files taken every second.
func (c *mongoConn) Tick(ctx context.Context, w *Writer, at time.Time) {
	c.page(ctx, w, "serverstatus", at, bson.D{{Key: "serverStatus", Value: 1}}, false)
	c.currentOp(ctx, w, at)
	// "mongotop", not "top": the OS collector writes top -bn1 to "top"
	c.page(ctx, w, "mongotop", at, bson.D{{Key: "top", Value: 1}}, false)
}

func (c *mongoConn) currentOp(ctx context.Context, w *Writer, at time.Time) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	cur, err := c.cl.Database("admin").Aggregate(ctx, mongo.Pipeline{
		{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}, {Key: "idleConnections", Value: false}}}}})
	if err != nil {
		w.Fail("currentop", err)
		return
	}
	defer cur.Close(ctx)
	var b bytes.Buffer
	b.WriteByte('[')
	n := 0
	for cur.Next(ctx) {
		var d bson.D
		if err := cur.Decode(&d); err != nil {
			continue
		}
		line, err := ejson(d)
		if err != nil {
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		b.Write(line)
		n++
	}
	if err := cur.Err(); err != nil {
		w.Fail("currentop", err)
	}
	b.WriteByte(']')
	w.Page("currentop", at, b.Bytes())
}

// secretKey matches the names of values that may hold a secret (docs/diag.md E5).
var secretKey = regexp.MustCompile(`(?i)(password|passwd|secret|token)`)

// maskDoc replaces secret values of getCmdLineOpts: keys in "parsed", and "--x=secret" or the
// argument after "--xPassword" in "argv".
func maskDoc(d bson.D) bson.D {
	out := make(bson.D, 0, len(d))
	for _, e := range d {
		switch {
		case secretKey.MatchString(e.Key):
			e.Value = "***"
		case e.Key == "argv":
			if a, ok := e.Value.(bson.A); ok {
				e.Value = maskArgv(a)
			}
		default:
			if sub, ok := e.Value.(bson.D); ok {
				e.Value = maskDoc(sub)
			}
		}
		out = append(out, e)
	}
	return out
}

func maskArgv(a bson.A) bson.A {
	out := make(bson.A, len(a))
	next := false
	for i, v := range a {
		s, ok := v.(string)
		switch {
		case !ok:
			out[i] = v
		case next:
			out[i], next = "***", false
		case strings.HasPrefix(s, "-") && secretKey.MatchString(s):
			if k, _, has := strings.Cut(s, "="); has {
				out[i] = k + "=***"
			} else {
				out[i], next = s, true
			}
		default:
			out[i] = s
		}
	}
	return out
}
