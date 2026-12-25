package postgresql

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/api"
)

func TestParseConf(t *testing.T) {
	c := ParseConf(`# comment
data_directory              = '/data/postgresql/data'
port = 5433   # trailing
log_line_prefix             = '%t:%r:%u@%d:[%p]: '   # pgBadger
archive_command = 'test ! -f /a/%f && cp %p /a/%f'
search_path = '"$user", public'
quoted = 'it''s'
Shared_Buffers 128MB
`)
	want := map[string]string{"data_directory": "/data/postgresql/data", "port": "5433", "log_line_prefix": "%t:%r:%u@%d:[%p]: ",
		"archive_command": "test ! -f /a/%f && cp %p /a/%f", "search_path": `"$user", public`, "quoted": "it's", "shared_buffers": "128MB"}
	for k, v := range want {
		if c[k] != v {
			t.Errorf("%s = %q, want %q", k, c[k], v)
		}
	}
}

func TestSettingsConfDir(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "postgresql.conf")
	os.WriteFile(conf, []byte("port = 5432\ninclude_dir = 'conf.d'\nlog_directory = 'log'\n"), 0o644)
	os.Mkdir(filepath.Join(dir, "conf.d"), 0o755)
	os.WriteFile(filepath.Join(dir, "conf.d", "z.conf"), []byte("port = 6000\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "conf.d", AgentConf), []byte(AgentConfText(map[string]string{"port": "5999"}, "/arch", false, "j1")), 0o644)
	e := &Engine{Paths: Paths{Conf: conf, ConfDir: filepath.Join(dir, "conf.d")}}
	opts, err := e.Settings()
	if err != nil {
		t.Fatal(err)
	}
	// files in name order: dba-agent.conf, then z.conf
	if opts["port"] != "6000" || !archiving(opts) || opts["wal_level"] != "replica" || opts["archive_timeout"] != "300" {
		t.Fatalf("%v", opts)
	}
	if opts["log_directory"] != filepath.Join(defaultDatadir, "log") {
		t.Fatalf("relative log_directory: %s", opts["log_directory"])
	}
	if !strings.Contains(opts["archive_command"], "/arch/%f.tmp") {
		t.Fatal(opts["archive_command"])
	}
	if strings.Contains(AgentConfText(nil, "/arch", true, "j"), "archive_command") {
		t.Fatal("no_binlog writes an archive_command")
	}
}

// TestScramKeys checks the key derivation against RFC 7677's example exchange (user, pencil).
func TestScramKeys(t *testing.T) {
	salt, _ := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	stored, server, err := scramKeys("pencil", salt, 4096)
	if err != nil {
		t.Fatal(err)
	}
	auth := "n=user,r=rOprNGfwEbeRWgbNEkqO,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096,c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0"
	h := hmac.New(sha256.New, server)
	h.Write([]byte(auth))
	if got := base64.StdEncoding.EncodeToString(h.Sum(nil)); got != "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Fatalf("server signature %s", got)
	}
	// ClientProof = ClientKey XOR HMAC(StoredKey, AuthMessage); H(ClientKey) must be StoredKey
	proof, _ := base64.StdEncoding.DecodeString("dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=")
	h = hmac.New(sha256.New, stored)
	h.Write([]byte(auth))
	sig := h.Sum(nil)
	client := make([]byte, len(proof))
	for i := range proof {
		client[i] = proof[i] ^ sig[i]
	}
	if s := sha256.Sum256(client); !bytes.Equal(s[:], stored) {
		t.Fatal("stored key does not match the RFC client proof")
	}
	v, err := ScramVerifier("x")
	if err != nil || !strings.HasPrefix(v, "SCRAM-SHA-256$4096:") || strings.Count(v, "$") != 2 || strings.Contains(v, "'") {
		t.Fatalf("verifier %q %v", v, err)
	}
}

func TestPGPass(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pgpass")
	if err := writePrivate(p, pgpassLine("127.0.0.1", "5432", "dba_agent", `a:b\c`)); err != nil {
		t.Fatal(err)
	}
	c, err := readPGPass(p)
	if err != nil || c.Host != "127.0.0.1" || c.Port != "5432" || c.User != "dba_agent" || c.Password != `a:b\c` {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestDSN(t *testing.T) {
	env := "# comment\nDATA_SOURCE_NAME=\"postgresql://exporter:CHANGE_ME@127.0.0.1:5432/postgres?sslmode=disable\"\nOPTIONS=\"--web.listen-address=:9187\"\n"
	out := SetDSN(env, exporterDSN("5433", "pw1"))
	if !strings.Contains(out, "# comment\n") || !strings.Contains(out, `OPTIONS="--web.listen-address=:9187"`) ||
		!strings.Contains(out, `DATA_SOURCE_NAME="postgresql://dba_exporter:pw1@127.0.0.1:5433/postgres?sslmode=disable"`) {
		t.Fatal(out)
	}
	if pw, err := DSNPassword(out); err != nil || pw != "pw1" {
		t.Fatal(pw, err)
	}
	if out := SetDSN("OPTIONS=x\n", "postgresql://u:p@h/d"); !strings.HasSuffix(out, "DATA_SOURCE_NAME=\"postgresql://u:p@h/d\"\n") {
		t.Fatal(out)
	}
}

func TestMajor(t *testing.T) {
	for v, want := range map[string]string{"19.0": "19", "2:19.0-1.DBA": "19", "19rc2": "19", "9.6.24": "9.6", "17.6 (Debian 17.6-1)": "17"} {
		if got := Major(v); got != want {
			t.Errorf("Major(%q) = %q, want %q", v, got, want)
		}
	}
	if RepoFor("19.1") != "postgresql19" {
		t.Fatal(RepoFor("19.1"))
	}
}

func TestFilterGlobals(t *testing.T) {
	in := `CREATE ROLE app;
ALTER ROLE app WITH NOSUPERUSER LOGIN PASSWORD 'SCRAM-SHA-256$x';
CREATE ROLE dba_agent;
ALTER ROLE dba_agent WITH SUPERUSER LOGIN PASSWORD 'SCRAM-SHA-256$y';
CREATE ROLE postgres;
ALTER ROLE postgres WITH SUPERUSER;
GRANT pg_monitor TO dba_exporter GRANTED BY postgres;
GRANT app TO bob;`
	out := FilterGlobals(in)
	for _, bad := range []string{"dba_agent", "dba_exporter", "ROLE postgres"} {
		if strings.Contains(out, bad) {
			t.Fatalf("%s kept:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "ALTER ROLE app") || !strings.Contains(out, "GRANT app TO bob") {
		t.Fatal(out)
	}
}

func TestControlValue(t *testing.T) {
	out := "pg_control version number:            1800\nDatabase system identifier:           7451234567890123456\n"
	if v, err := ControlValue(out, "Database system identifier"); err != nil || v != "7451234567890123456" {
		t.Fatal(v, err)
	}
}

func TestOldName(t *testing.T) {
	if n := oldName(strings.Repeat("x", 60), "20261225T010203Z"); len(n) != 63 || !strings.HasSuffix(n, "_before_restore_20261225T010203Z") {
		t.Fatal(n, len(n))
	}
}

func TestUntarRefusesEscape(t *testing.T) {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: "../evil", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte("x"))
	tw.Close()
	if err := untar(tar.NewReader(&b), t.TempDir(), os.Getuid(), os.Getgid()); err == nil || !strings.Contains(err.Error(), "leaves") {
		t.Fatalf("want refusal, got %v", err)
	}
}

func TestArchived(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"000000010000000000000003", "000000010000000000000002", "00000002.history",
		"000000010000000000000004.tmp", "000000010000000000000002.00000028.backup", "junk"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	got, err := archived(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := "00000002.history 000000010000000000000002 000000010000000000000002.00000028.backup 000000010000000000000003"
	if strings.Join(got, " ") != want {
		t.Fatalf("%v", got)
	}
}

type fakeSys struct {
	pkgjobs.System
	calls []string
	fail  string // the action that fails
}

func (f *fakeSys) Control(_ context.Context, action, unit string) error {
	f.calls = append(f.calls, action+" "+unit)
	if action == f.fail {
		return errors.New(action + " failed")
	}
	return nil
}

// TestPutBack: a physical restore that fails after moving the data aside puts it back and starts.
func TestPutBack(t *testing.T) {
	dir := t.TempDir()
	data, old := filepath.Join(dir, "data"), filepath.Join(dir, "data.before-restore-x")
	os.MkdirAll(filepath.Join(data, "restored"), 0o700)
	os.MkdirAll(filepath.Join(old, "original"), 0o700)
	os.MkdirAll(filepath.Join(dir, "conf.d"), 0o755)
	os.WriteFile(filepath.Join(dir, "conf.d", recoveryConf), []byte("x"), 0o644)
	sys := &fakeSys{}
	now := time.Date(2026, 12, 25, 7, 0, 0, 0, time.UTC)
	h := Restore{Engine: &Engine{Sys: sys, Paths: Paths{ConfDir: filepath.Join(dir, "conf.d")}}, Now: func() time.Time { return now }}
	var res api.RestoreResult
	err := h.putBack(data, old, &res, errors.New("recovery ended early"))
	if err == nil || !strings.Contains(err.Error(), "recovery ended early") || !strings.Contains(err.Error(), "runs on it") {
		t.Fatalf("err = %v", err)
	}
	failed := data + ".failed-restore-20261225T070000Z"
	if _, e := os.Stat(filepath.Join(data, "original")); e != nil {
		t.Error("old data not back")
	}
	if _, e := os.Stat(filepath.Join(failed, "restored")); e != nil || res.OldDatadir != failed {
		t.Errorf("restored data not kept: %v %q", e, res.OldDatadir)
	}
	if _, e := os.Stat(filepath.Join(dir, "conf.d", recoveryConf)); !os.IsNotExist(e) {
		t.Error("recovery conf left")
	}
	if strings.Join(sys.calls, ",") != "stop "+Unit+",start "+Unit {
		t.Errorf("calls %v", sys.calls)
	}
	// no old directory: stopped, nothing moved
	sys2 := &fakeSys{}
	h.Sys = sys2
	if err := h.putBack(data, "", &res, errors.New("x")); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("err = %v", err)
	}
}
