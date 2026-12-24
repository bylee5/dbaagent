package logship

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// MongoDB oplog source (docs/log-collection.md 3.2, 11.1, LA12): the agent reads local.oplog.rs
// with its own position (apart from PITR shipping, which reads it only when PITR is on) and sends
// a per-minute change summary, commands and security events. Documents are dropped as soon as
// they are counted.

const oplogBatch = 5000

// oplogCursor is the saved position: From and whether From itself is read again (the first
// entry of a minute not sent yet), and the newest minute already sent.
type oplogCursor struct {
	From       logparse.OplogPos `json:"from"`
	Inclusive  bool              `json:"inclusive,omitempty"`
	LastClosed time.Time         `json:"last_closed,omitempty"`
}

// oplogAPI is what the source needs from the server; tests replace it.
type oplogAPI interface {
	// edge is the timestamp of the oldest or the newest entry.
	edge(ctx context.Context, newest bool) (logparse.OplogPos, error)
	// after lists up to limit entries after from (from itself too when inclusive), oldest first.
	after(ctx context.Context, from logparse.OplogPos, inclusive bool, limit int) ([]bson.Raw, error)
	close()
}

var errNoOplog = errors.New("no local.oplog.rs: not a replica set member")

type mongoOplog struct{ cl *mongo.Client }

func (m mongoOplog) coll() *mongo.Collection { return m.cl.Database("local").Collection("oplog.rs") }

func (m mongoOplog) edge(ctx context.Context, newest bool) (logparse.OplogPos, error) {
	dir := 1
	if newest {
		dir = -1
	}
	var d struct {
		TS bson.Timestamp `bson:"ts"`
	}
	err := m.coll().FindOne(ctx, bson.D{}, options.FindOne().SetSort(bson.D{{Key: "$natural", Value: dir}}).
		SetProjection(bson.D{{Key: "ts", Value: 1}})).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return logparse.OplogPos{}, errNoOplog
	}
	return logparse.OplogPos{T: d.TS.T, I: d.TS.I}, err
}

func (m mongoOplog) after(ctx context.Context, from logparse.OplogPos, inclusive bool, limit int) ([]bson.Raw, error) {
	op := "$gt"
	if inclusive {
		op = "$gte"
	}
	cur, err := m.coll().Find(ctx, bson.D{{Key: "ts", Value: bson.D{{Key: op, Value: bson.Timestamp{T: from.T, I: from.I}}}}},
		options.Find().SetSort(bson.D{{Key: "$natural", Value: 1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []bson.Raw
	for cur.Next(ctx) {
		out = append(out, append(bson.Raw(nil), cur.Current...))
	}
	return out, cur.Err()
}

func (m mongoOplog) close() { _ = m.cl.Disconnect(context.Background()) }

type oplogSource struct {
	*shipper
	store   *posStore
	connect func(ctx context.Context) (oplogAPI, error)
	poll    time.Duration
	retry   time.Duration
	sum     *logparse.OplogSummary
}

func (o *oplogSource) load() (oplogCursor, bool) {
	p, ok := o.store.get(o.name)
	if !ok || p.Cursor == "" {
		return oplogCursor{}, false
	}
	var c oplogCursor
	if json.Unmarshal([]byte(p.Cursor), &c) != nil || c.From.IsZero() {
		return oplogCursor{}, false
	}
	return c, true
}

func (o *oplogSource) save(c oplogCursor) {
	j, _ := json.Marshal(c)
	if err := o.store.put(o.name, pos{Cursor: string(j)}); err != nil {
		o.log.Warn("log position not saved", "err", err)
	}
}

func (o *oplogSource) run(ctx context.Context) {
	cur, have := o.load()
	o.sum.LastClosed = cur.LastClosed
	var api_ oplogAPI
	defer func() {
		if api_ != nil {
			api_.close()
		}
	}()
	for ctx.Err() == nil {
		if api_ == nil {
			a, err := o.connect(ctx)
			if err != nil {
				o.setState(api.LogStateWaiting, err.Error())
				sleep(ctx, o.retry)
				continue
			}
			api_ = a
		}
		fail := func(err error) {
			state := api.LogStateFailing
			if errors.Is(err, errNoOplog) {
				state = api.LogStateWaiting
			}
			o.setState(state, err.Error())
			api_.close()
			api_ = nil
			sleep(ctx, o.retry)
		}
		if !have {
			newest, err := o.edge(ctx, api_, true)
			if err != nil {
				fail(err)
				continue
			}
			cur, have = oplogCursor{From: newest}, true // start at the end (4.2 step 1)
			o.save(cur)
		}
		oldest, err := o.edge(ctx, api_, false)
		if err != nil {
			fail(err)
			continue
		}
		if older(cur.From, oldest) {
			// the oplog rolled over what was not read yet
			o.addGap()
			o.log.Warn("oplog entries gone before they were read", "from", cur.From.String(), "oldest", oldest.String())
			cur = oplogCursor{From: oldest, Inclusive: true, LastClosed: o.sum.LastClosed}
		}
		docs, err := api_.after(ctx, cur.From, cur.Inclusive, oplogBatch)
		if err != nil {
			fail(err)
			continue
		}
		last := cur.From
		for _, d := range docs {
			rows, p, err := o.sum.Add(d)
			if err != nil {
				o.log.Warn("oplog entry not read", "err", err)
				continue
			}
			o.addRows(ctx, rows)
			last = p
			if o.full() {
				if err := o.flush(ctx); err != nil {
					return
				}
			}
		}
		o.addRows(ctx, o.sum.CloseMinutes(o.now(), false))
		if err := o.flush(ctx); err != nil {
			return
		}
		// next round reads after the last entry; a restart reads the open minutes again
		next := oplogCursor{From: last, LastClosed: o.sum.LastClosed}
		if r := o.sum.Resume(); !r.IsZero() {
			next.From, next.Inclusive = r, true
		}
		o.save(next)
		cur = oplogCursor{From: last, LastClosed: o.sum.LastClosed}
		if st := o.status(); st.State != api.LogStateOK || st.Error != "" {
			o.setState(api.LogStateOK, "")
		}
		if len(docs) < oplogBatch {
			if o.sum.Resume().IsZero() {
				o.caughtUp()
			}
			sleep(ctx, o.poll)
		}
	}
}

func (o *oplogSource) edge(ctx context.Context, a oplogAPI, newest bool) (logparse.OplogPos, error) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return a.edge(c, newest)
}

func older(a, b logparse.OplogPos) bool { return a.T < b.T || (a.T == b.T && a.I < b.I) }

// mongoOplogConnect opens the oplog through the engine's admin connection.
func mongoOplogConnect(open func() (*mongo.Client, error)) func(context.Context) (oplogAPI, error) {
	return func(context.Context) (oplogAPI, error) {
		if open == nil {
			return nil, ErrNoEngine
		}
		cl, err := open()
		if err != nil {
			return nil, err
		}
		return mongoOplog{cl: cl}, nil
	}
}
