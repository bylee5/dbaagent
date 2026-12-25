package mongodb

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func testSet(ms ...bson.M) bson.M {
	a := bson.A{}
	for _, m := range ms {
		a = append(a, m)
	}
	return bson.M{"_id": "rs0", "version": int32(4), "members": a}
}

func TestRaisePriority(t *testing.T) {
	cfg := testSet(
		bson.M{"_id": 0, "host": "a:27017", "priority": 2.0, "votes": int32(1)},
		bson.M{"_id": 1, "host": "b:27017", "votes": int32(1)},
		bson.M{"_id": 2, "host": "c:27017", "priority": 0, "votes": int32(0)},
	)
	next, p, err := raisePriority(cfg, "b:27017")
	if err != nil || p != 3 || next == nil || num(next["version"]) != 5 {
		t.Fatalf("raise: %v %d %v", err, p, next)
	}
	if got := priorityOf(members(next)[1]); got != 3 {
		t.Fatalf("priority %d", got)
	}
	if again, p, err := raisePriority(next, "b:27017"); err != nil || again != nil || p != 3 {
		t.Fatalf("already highest: %v %d %v", err, p, again)
	}
	if _, _, err := raisePriority(cfg, "c:27017"); err == nil || !strings.Contains(err.Error(), "no vote") {
		t.Fatalf("no vote: %v", err)
	}
	if _, _, err := raisePriority(cfg, "z:27017"); err == nil {
		t.Fatal("unknown member")
	}
	top := testSet(bson.M{"host": "a:27017", "priority": 1000, "votes": 1}, bson.M{"host": "b:27017", "votes": 1})
	if _, _, err := raisePriority(top, "b:27017"); err == nil {
		t.Fatal("priority 1000")
	}
}

func TestRemoveMember(t *testing.T) {
	cfg := testSet(
		bson.M{"_id": 0, "host": "a:27017", "votes": int32(1)},
		bson.M{"_id": 1, "host": "b:27017", "votes": int32(1)},
		bson.M{"_id": 2, "host": "c:27017", "votes": int32(1)},
		bson.M{"_id": 3, "host": "d:27017", "votes": int32(0)},
	)
	all := map[string]bool{"a:27017": true, "b:27017": true, "c:27017": true, "d:27017": true}
	next, vote, err := removeMember(cfg, "c:27017", all)
	if err != nil || !vote || len(members(next)) != 3 || num(next["version"]) != 5 {
		t.Fatalf("remove: %v %v %v", err, vote, next)
	}
	if n, _, err := removeMember(cfg, "x:27017", all); n != nil || err != nil {
		t.Fatalf("absent: %v %v", n, err)
	}
	// b down: removing c leaves a, b voting with only a up, no majority
	if _, _, err := removeMember(cfg, "c:27017", map[string]bool{"a:27017": true}); err == nil || !strings.Contains(err.Error(), "majority") {
		t.Fatalf("majority: %v", err)
	}
	if _, vote, err := removeMember(cfg, "d:27017", map[string]bool{"a:27017": true, "b:27017": true}); err != nil || vote {
		t.Fatalf("non-voter: %v %v", err, vote)
	}
	one := testSet(bson.M{"host": "a:27017", "votes": 1}, bson.M{"host": "d:27017", "votes": 0})
	if _, _, err := removeMember(one, "a:27017", all); err == nil {
		t.Fatal("last voter")
	}
}
