package mongodb

import (
	"encoding/json"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
)

// TestVotersAfter: joining members get votes only while the voting members stay odd (max 7).
func TestVotersAfter(t *testing.T) {
	for _, tc := range []struct{ voters, joining, want int }{
		{1, 1, 0}, // 1 → 2 would be even: the new member waits
		{1, 2, 2}, // 1 → 3
		{3, 1, 0},
		{3, 2, 2},
		{2, 1, 1}, // an even set made elsewhere becomes odd
		{5, 4, 2}, // 7 at most
		{7, 1, 0},
	} {
		if got := votersAfter(tc.voters, tc.joining); got != tc.want {
			t.Errorf("votersAfter(%d, %d) = %d, want %d", tc.voters, tc.joining, got, tc.want)
		}
	}
}

func TestAddAndPromote(t *testing.T) {
	cfg := bson.M{"_id": "rs0", "version": int32(3), "members": bson.A{
		bson.M{"_id": int32(0), "host": "db-dev-01:27017", "priority": 1.0, "votes": int32(1)},
	}}
	next, err := addMember(cfg, "db-dev-02:27017")
	if err != nil || next == nil {
		t.Fatal(next, err)
	}
	ms := members(next)
	if num(next["version"]) != 4 || len(ms) != 2 || num(ms[1]["_id"]) != 1 || num(ms[1]["votes"]) != 0 || !joining(ms[1]) || joining(ms[0]) {
		t.Fatalf("added %+v", next)
	}
	if again, err := addMember(next, "db-dev-02:27017"); err != nil || again != nil {
		t.Fatalf("added twice: %+v %v", again, err)
	}
	p := promote(next, "db-dev-02:27017")
	ms = members(p)
	if num(p["version"]) != 5 || num(ms[1]["votes"]) != 1 || num(ms[1]["priority"]) != 1 || joining(ms[1]) {
		t.Fatalf("promoted %+v", p)
	}
	if len(members(cfg)) != 1 {
		t.Fatal("addMember changed its input")
	}
}

// TestRSJoinParams: the secrets open only with this agent's key and carry every account.
func TestRSJoinParams(t *testing.T) {
	k, _ := jobkey.Load(t.TempDir())
	other, _ := jobkey.Load(t.TempDir())
	good := api.RSJoinSecrets{KeyFile: strings.Repeat("k", 100), Passwords: map[string]string{
		userAdmin: strings.Repeat("A1", 16), userBackup: strings.Repeat("B2", 16), userExporter: strings.Repeat("C3", 16)}}
	seal := func(to *jobkey.Key, s api.RSJoinSecrets) string {
		b, _ := json.Marshal(s)
		out, err := jobkey.Seal(to.Recipient(), b)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	missing := good
	missing.Passwords = map[string]string{userAdmin: good.Passwords[userAdmin]}
	for _, tc := range []struct {
		name string
		p    api.RSJoinParams
		want string
	}{
		{"ok", api.RSJoinParams{Engine: "mongodb", SetName: "rs0", Secrets: seal(k, good)}, ""},
		{"engine", api.RSJoinParams{Engine: "mysql", SetName: "rs0", Secrets: seal(k, good)}, "for mongodb"},
		{"set", api.RSJoinParams{Engine: "mongodb", Secrets: seal(k, good)}, "set_name"},
		{"other key", api.RSJoinParams{Engine: "mongodb", SetName: "rs0", Secrets: seal(other, good)}, "secrets"},
		{"missing account", api.RSJoinParams{Engine: "mongodb", SetName: "rs0", Secrets: seal(k, missing)}, "dba_backup"},
	} {
		raw, _ := json.Marshal(tc.p)
		_, s, err := (RSJoin{Key: k}).parse(api.Job{Params: raw})
		switch {
		case tc.want == "" && (err != nil || s.KeyFile != good.KeyFile):
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	raw, _ := json.Marshal(api.RSMemberAddParams{Engine: "mongodb", Member: "db-dev-02"})
	if _, err := (RSMemberAdd{}).parse(api.Job{Params: raw}); err == nil {
		t.Error("member without a port: no error")
	}
}
