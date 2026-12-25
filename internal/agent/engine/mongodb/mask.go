package mongodb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bylee5/dbaagent/internal/api"
)

// maskBatch is how many documents one bulk write changes.
const maskBatch = 1000

// Mask applies masking rules after a restore (docs/masking.md 4). null and fixed are one
// updateMany; the string methods read each document's value and write the mask computed by
// api.MaskString in batches. A collection that was not restored is skipped. A value that is
// not a string (or is in an array) fails the job.
func (e *Engine) Mask(ctx context.Context, rules []api.MaskRule, salt string, prog func(string)) ([]api.MaskedColumn, error) {
	cl, _, err := e.admin()
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var out []api.MaskedColumn
	for _, r := range rules {
		db := cl.Database(r.DB)
		names, err := db.ListCollectionNames(ctx, bson.D{{Key: "name", Value: r.Table}})
		if err != nil {
			return out, err
		}
		if len(names) == 0 {
			out = append(out, api.MaskedColumn{Rule: r.String(), Skipped: "collection not restored"})
			continue
		}
		prog("masking " + r.String())
		n, err := maskCollection(ctx, db.Collection(r.Table), r, salt)
		if err != nil {
			return out, fmt.Errorf("%s: %w", r, err)
		}
		out = append(out, api.MaskedColumn{Rule: r.String(), Rows: n})
	}
	return out, nil
}

func maskCollection(ctx context.Context, coll *mongo.Collection, r api.MaskRule, salt string) (int64, error) {
	filter := bson.D{{Key: r.Column, Value: bson.D{{Key: "$exists", Value: true}, {Key: "$ne", Value: nil}}}}
	switch r.Method {
	case api.MaskNull, api.MaskFixed:
		var v any
		if r.Method == api.MaskFixed {
			v = r.Value
		}
		res, err := coll.UpdateMany(ctx, filter, bson.D{{Key: "$set", Value: bson.D{{Key: r.Column, Value: v}}}})
		if err != nil {
			return 0, err
		}
		return res.ModifiedCount, nil
	}
	cur, err := coll.Find(ctx, filter, options.Find().SetProjection(bson.D{{Key: r.Column, Value: 1}}))
	if err != nil {
		return 0, err
	}
	defer cur.Close(ctx)
	var n int64
	var batch []mongo.WriteModel
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		res, err := coll.BulkWrite(ctx, batch, options.BulkWrite().SetOrdered(false))
		if err != nil {
			return err
		}
		n += res.ModifiedCount
		batch = batch[:0]
		return nil
	}
	for cur.Next(ctx) {
		var doc bson.M
		if err := cur.Decode(&doc); err != nil {
			return n, err
		}
		v, err := fieldValue(doc, r.Column)
		if err != nil {
			return n, fmt.Errorf("_id %v: %w", doc["_id"], err)
		}
		m, err := api.MaskString(r.Method, v, r.Value, salt, 0)
		if err != nil {
			return n, err
		}
		batch = append(batch, mongo.NewUpdateOneModel().SetFilter(bson.D{{Key: "_id", Value: doc["_id"]}}).
			SetUpdate(bson.D{{Key: "$set", Value: bson.D{{Key: r.Column, Value: m}}}}))
		if len(batch) >= maskBatch {
			if err := flush(); err != nil {
				return n, err
			}
		}
	}
	if err := cur.Err(); err != nil {
		return n, err
	}
	return n, flush()
}

// fieldValue is the string at a dotted path of doc.
func fieldValue(doc bson.M, path string) (string, error) {
	var cur any = doc
	for _, k := range strings.Split(path, ".") {
		switch d := cur.(type) {
		case bson.M:
			cur = d[k]
		case bson.D:
			var next any
			for _, e := range d {
				if e.Key == k {
					next = e.Value
				}
			}
			cur = next
		case bson.A:
			return "", errors.New(path + " is in an array: arrays are not masked")
		default:
			return "", fmt.Errorf("%s: %T is not a document", path, cur)
		}
	}
	s, ok := cur.(string)
	if !ok {
		return "", fmt.Errorf("%s is %T, not a string", path, cur)
	}
	return s, nil
}
