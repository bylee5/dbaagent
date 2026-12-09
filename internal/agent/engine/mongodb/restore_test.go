package mongodb

import (
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

func TestParseRestore(t *testing.T) {
	job := func(s string) api.Job { return api.Job{Params: []byte(s)} }
	p, err := parseRestore(job(`{"engine":"mongodb","mode":"partial","backup_id":"20261208T030000Z-abcdef","include":["app","app.t.x"]}`), api.EnvDev, "db1")
	if err != nil || p.SourceHost != "db1" || p.SourceEnv != api.EnvDev {
		t.Fatal(p, err)
	}
	for _, bad := range []string{
		`{"mode":"x","backup_id":"20261208T030000Z-abcdef"}`,
		`{"mode":"partial","backup_id":"20261208T030000Z-abcdef"}`,
		`{"mode":"partial","backup_id":"20261208T030000Z-abcdef","include":["admin"]}`,
		`{"mode":"partial","backup_id":"20261208T030000Z-abcdef","include":["a$b"]}`,
		`{"mode":"partial","backup_id":"20261208T030000Z-abcdef","include":["app"],"until":"2026-12-08T00:00:00Z"}`,
		`{"mode":"in-place","backup_id":"20261208T030000Z-abcdef","include":["app"]}`,
		`{"mode":"in-place","backup_id":"bad"}`,
		`{"mode":"in-place","backup_id":"20261208T030000Z-abcdef","source_env":"../x"}`,
	} {
		if _, err := parseRestore(job(bad), api.EnvDev, "db1"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestOplogChain(t *testing.T) {
	ts := func(t uint32) oplog.Timestamp { return oplog.Timestamp{T: t} }
	obj := func(a, l uint32) s3store.Object { return s3store.Object{Key: "p/" + oplog.Name(ts(a), ts(l))} }
	objs := []s3store.Object{obj(100, 200), obj(300, 400), obj(200, 300), {Key: "p/junk"}}
	got, err := oplogChain(append([]s3store.Object{}, objs...), ts(250), ts(350))
	if err != nil || len(got) != 2 || got[0].Key != obj(200, 300).Key || got[1].Key != obj(300, 400).Key {
		t.Fatal(got, err)
	}
	if _, err := oplogChain(append([]s3store.Object{}, objs...), ts(250), ts(500)); err == nil || !strings.Contains(err.Error(), "reaches") {
		t.Fatal(err)
	}
	gap := []s3store.Object{obj(100, 200), obj(250, 400)}
	if _, err := oplogChain(gap, ts(150), ts(300)); err == nil || !strings.Contains(err.Error(), "gap") {
		t.Fatal(err)
	}
	late := []s3store.Object{obj(300, 400)}
	if _, err := oplogChain(late, ts(150), ts(350)); err == nil || !strings.Contains(err.Error(), "starts at") {
		t.Fatal(err)
	}
}
