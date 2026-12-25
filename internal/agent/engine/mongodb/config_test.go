package mongodb

import (
	"encoding/json"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestConfigApplyParse(t *testing.T) {
	h := ConfigApply{}
	job := func(p string) api.Job { return api.Job{Params: json.RawMessage(p)} }
	if _, err := h.parse(job(`{"engine":"mongodb","set":{"setParameter.cursorTimeoutMillis":"600000","operationProfiling.slowOpThresholdMs":"200","net.maxIncomingConnections":"5000"}}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"engine":"mysql","set":{"a.b":"1"}}`,
		`{"engine":"mongodb","set":{}}`,
		`{"engine":"mongodb","set":{"net":"1"}}`,
		`{"engine":"mongodb","set":{"security.authorization":"disabled"}}`,
		`{"engine":"mongodb","set":{"replication.replSetName":"x"}}`,
		`{"engine":"mongodb","set":{"systemLog.path":"/tmp/x"}}`,
		`{"engine":"mongodb","set":{"net.port":"1"}}`,
		`{"engine":"mongodb","set":{"setParameter.x":"1 # c"}}`,
	} {
		if _, err := h.parse(job(bad)); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func TestLiveKind(t *testing.T) {
	for k, want := range map[string]string{"setParameter.cursorTimeoutMillis": "param:cursorTimeoutMillis",
		"systemLog.verbosity": "param:logLevel", "operationProfiling.slowOpThresholdMs": "slowms:",
		"net.maxIncomingConnections": ":", "operationProfiling.mode": ":"} {
		kind, p := liveKind(k)
		if kind+":"+p != want {
			t.Errorf("%s: %s:%s, want %s", k, kind, p, want)
		}
	}
}

func TestTypedAndSame(t *testing.T) {
	if typed("true") != true || typed("5") != int32(5) || typed("5000000000") != int64(5000000000) ||
		typed("0.5") != 0.5 || typed("abc") != "abc" {
		t.Fatal("typed")
	}
	for _, c := range []struct {
		got  any
		want string
		same bool
	}{{int32(200), "200", true}, {200.0, "200", true}, {true, "true", true}, {"snappy", "snappy", true},
		{int64(5), "6", false}, {nil, "1", false}} {
		if sameConf(c.got, c.want) != c.same {
			t.Errorf("sameConf(%v, %q)", c.got, c.want)
		}
	}
}
