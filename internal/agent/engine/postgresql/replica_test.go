package postgresql

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestSlotName(t *testing.T) {
	for in, want := range map[string]string{
		"db-stg-02":             "dba_db_stg_02",
		"DB-Prod-01.corp.local": "dba_db_prod_01_corp_local",
		strings.Repeat("a", 80): "dba_" + strings.Repeat("a", 59),
	} {
		if got := SlotName(in); got != want {
			t.Errorf("SlotName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHBAWith(t *testing.T) {
	orig := "# comment\nlocal all all peer\nhost all all 127.0.0.1/32 scram-sha-256\n"
	a := HBAWith(orig, hbaLines([]string{"10.0.0.5"}))
	if !strings.HasPrefix(a, hbaBegin+"\nhost    replication     dba_repl        10.0.0.5/32") {
		t.Fatalf("block not at the top:\n%s", a)
	}
	if !strings.Contains(a, "# comment\nlocal all all peer\n") {
		t.Fatalf("lost the rest:\n%s", a)
	}
	// a second host keeps the first; the same host again changes nothing
	b := HBAWith(a, hbaLines([]string{"10.0.0.6", "fe80::1", "not-an-ip"}))
	for _, w := range []string{"10.0.0.5/32", "10.0.0.6/32", "fe80::1/128"} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s:\n%s", w, b)
		}
	}
	if strings.Count(b, hbaBegin) != 1 || strings.Contains(b, "not-an-ip") {
		t.Errorf("bad block:\n%s", b)
	}
	if c := HBAWith(b, hbaLines([]string{"10.0.0.6"})); c != b {
		t.Errorf("not idempotent:\n%s\n---\n%s", b, c)
	}
}

func TestLocalOnly(t *testing.T) {
	for in, want := range map[string]bool{"": true, "localhost": true, "localhost, 127.0.0.1": true, "*": false, "10.0.0.5": false, "localhost,10.0.0.5": false} {
		if got := localOnly(in); got != want {
			t.Errorf("localOnly(%q) = %v", in, got)
		}
	}
}

func TestParseLSN(t *testing.T) {
	a, err := ParseLSN("16/B374D848")
	if err != nil || a != 0x16_B374D848 {
		t.Fatalf("ParseLSN = %x, %v", a, err)
	}
	b, _ := ParseLSN("16/B374D849")
	if b <= a {
		t.Fatal("order")
	}
	if _, err := ParseLSN("nope"); err == nil {
		t.Fatal("want an error")
	}
}

func TestControlData(t *testing.T) {
	out := `pg_control version number:            1800
Database cluster state:               shut down
pg_control last modified:             Fri 26 Dec 2026 01:00:00 AM UTC
Latest checkpoint location:           0/3000028
Latest checkpoint's REDO location:    0/3000028
`
	st, ck := controlData(out)
	if st != "shut down" || ck != "0/3000028" {
		t.Fatalf("got %q %q", st, ck)
	}
}

type fakeKey map[string]string

func (k fakeKey) Open(s string) ([]byte, error) { return []byte(k[s]), nil }

func TestReplicaStartParse(t *testing.T) {
	sec, _ := json.Marshal(api.RSJoinSecrets{Passwords: map[string]string{userAgent: "a", userExporter: "e"}})
	key := fakeKey{"pw": "Abcdefghijklmnopqrstuvwx12", "sec": string(sec), "half": `{"passwords":{"dba_agent":"a"}}`}
	h := ReplicaStart{Key: key}
	job := func(p api.ReplicaStartParams) api.Job {
		b, _ := json.Marshal(p)
		return api.Job{Hostname: "db-stg-02", Params: b}
	}
	r, err := h.parse(job(api.ReplicaStartParams{Engine: api.EnginePostgreSQL, SourceHost: "db-stg-01", SourcePort: 5432, Password: "pw", Secrets: "sec"}))
	if err != nil || r.sec.Passwords[userExporter] != "e" || r.self != "db-stg-02" || r.port != "5432" {
		t.Fatalf("parse: %+v %v", r, err)
	}
	if _, err := h.parse(job(api.ReplicaStartParams{Engine: api.EnginePostgreSQL, SourceHost: "db-stg-01", SourcePort: 5432, Password: "pw", Rejoin: true})); err != nil {
		t.Fatalf("rejoin needs no secrets: %v", err)
	}
	for name, p := range map[string]api.ReplicaStartParams{
		"engine":  {Engine: api.EngineMySQL, SourceHost: "db-stg-01", SourcePort: 5432, Password: "pw", Secrets: "sec"},
		"host":    {Engine: api.EnginePostgreSQL, SourceHost: "db stg", SourcePort: 5432, Password: "pw", Secrets: "sec"},
		"port":    {Engine: api.EnginePostgreSQL, SourceHost: "db-stg-01", Password: "pw", Secrets: "sec"},
		"secrets": {Engine: api.EnginePostgreSQL, SourceHost: "db-stg-01", SourcePort: 5432, Password: "pw", Secrets: "half"},
	} {
		if _, err := h.parse(job(p)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPGSwitchoverParse(t *testing.T) {
	b, _ := json.Marshal(api.SwitchoverParams{Engine: api.EnginePostgreSQL, Peer: "db-stg-02:5432"})
	p, host, port, _, err := parsePGSwitchover(api.Job{Params: b}, nil, "switchover_promote", false)
	if err != nil || host != "db-stg-02" || port != "5432" || p.WaitSeconds != 60 {
		t.Fatalf("got %v %s %s %v", p, host, port, err)
	}
	if _, _, _, _, err := parsePGSwitchover(api.Job{Params: b}, nil, "switchover_demote", true); err == nil {
		t.Fatal("demote needs the password")
	}
	bad, _ := json.Marshal(api.SwitchoverParams{Engine: api.EnginePostgreSQL, Peer: "db-stg-02"})
	if _, _, _, _, err := parsePGSwitchover(api.Job{Params: bad}, nil, "x", false); err == nil {
		t.Fatal("want host:port")
	}
}
