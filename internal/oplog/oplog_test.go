package oplog

import "testing"

func TestNames(t *testing.T) {
	a, l := Timestamp{1733712000, 3}, Timestamp{1733712300, 0}
	n := Name(a, l)
	if n != "1733712000.0000000003-1733712300.0000000000.bson.gz" {
		t.Fatal(n)
	}
	ga, gl, ok := ParseName("backups/dev/db1/mongodb/oplog/abc/" + n)
	if !ok || ga != a || gl != l {
		t.Fatal(ga, gl, ok)
	}
	if _, _, ok := ParseName("x.bson.gz"); ok {
		t.Fatal("bad name parsed")
	}
	if _, _, ok := ParseName(Name(l, a)); ok {
		t.Fatal("reversed range parsed")
	}
	if (Timestamp{5, 0}).Prev() != (Timestamp{4, ^uint32(0)}) || (Timestamp{5, 2}).Prev() != (Timestamp{5, 1}) {
		t.Fatal("prev")
	}
	if ts, err := Parse("12:3"); err != nil || ts != (Timestamp{12, 3}) || ts.Arg() != "12:3" {
		t.Fatal(ts, err)
	}
	if Name(a, l) >= Name(l, Timestamp{1733712301, 0}) {
		t.Fatal("names do not sort in time order")
	}
}
