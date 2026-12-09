package mongodb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rpmConf is the rpmbuilder common/mongod.conf, shortened.
const rpmConf = `# header comment
storage:
  dbPath: /data/mongodb/data
  # cache
  #wiredTiger:
  #  engineConfig:
  #    cacheSizeGB: 4

systemLog:
  destination: file
  path: /data/mongodb/logs/mongod.log
  logAppend: true

net:
  port: 27017
  bindIp: 127.0.0.1
  unixDomainSocket:
    pathPrefix: /data/mongodb

security:
  authorization: enabled
  keyFile: /etc/mongodb/keyfile

replication:
  replSetName: rs0
`

func TestParseAndEditConf(t *testing.T) {
	c, err := parseConf([]byte(rpmConf))
	if err != nil {
		t.Fatal(err)
	}
	if c.DBPath != "/data/mongodb/data" || c.Port != 27017 || c.ReplSet != "rs0" || c.KeyFile != "/etc/mongodb/keyfile" ||
		!c.Auth || c.BindIP != "127.0.0.1" || c.LogPath != "/data/mongodb/logs/mongod.log" {
		t.Fatalf("%+v", c)
	}
	out, err := EditConf(rpmConf, map[string]string{
		"net.bindIp":              "127.0.0.1,10.0.0.5",
		"replication.oplogSizeMB": "51200",
		"storage.wiredTiger.engineConfig.cacheSizeGB": "4",
	}, "dba-agent install j1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# header comment", "bindIp: 127.0.0.1,10.0.0.5 # dba-agent install j1", "oplogSizeMB: 51200",
		"cacheSizeGB: 4", "keyFile: /etc/mongodb/keyfile"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	c2, err := parseConf([]byte(out))
	if err != nil || c2.BindIP != "127.0.0.1,10.0.0.5" || c2.Port != 27017 {
		t.Fatalf("%+v %v", c2, err)
	}
	if _, err := EditConf(rpmConf, map[string]string{"net": "x"}, ""); err == nil {
		t.Error("replacing a section with a value was accepted")
	}
	if _, err := EditConf(rpmConf, map[string]string{"net.port.x": "1"}, ""); err == nil {
		t.Error("a key under a value was accepted")
	}
	if _, err := EditConf(rpmConf, map[string]string{"bad key": "1"}, ""); err == nil {
		t.Error("a bad key was accepted")
	}
}

func TestBindFor(t *testing.T) {
	c := serverConf{BindIP: "127.0.0.1"}
	set := map[string]string{}
	if err := bindFor(c, set, "localhost"); err != nil || set["net.bindIp"] != "" {
		t.Fatal(err, set) // loopback member: nothing to add
	}
	set = map[string]string{"net.bindIp": "127.0.0.1"}
	if err := bindFor(c, set, "localhost"); err != nil {
		t.Fatal(err)
	}
	if err := bindFor(serverConf{BindIPAll: true}, map[string]string{}, "no-such-host.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := bindFor(c, map[string]string{}, "no-such-host.invalid"); err == nil {
		t.Fatal("an unresolvable member was accepted")
	}
}

func TestSecretsAndExporterEnv(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s", "mongodb.conf")
	in := secrets{Admin: account{"dba_admin", "pw1"}, Backup: account{"dba_backup", "pw2"}}
	if err := writePrivate(p, in.render()); err != nil {
		t.Fatal(err)
	}
	out, err := loadSecrets(p)
	if err != nil || out != in {
		t.Fatal(out, err)
	}
	if err := os.WriteFile(p, []byte("[admin]\nuser=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSecrets(p); err == nil {
		t.Fatal("incomplete secrets accepted")
	}

	env := filepath.Join(dir, "mongodb-exporter.env")
	pkg := "# comment\nMONGODB_URI=\"mongodb://exporter:CHANGE_ME@127.0.0.1:27017/admin\"\n\nOPTIONS=\"--web.listen-address=:9216\"\n"
	if err := os.WriteFile(env, []byte(pkg), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := setExporterURI(env, "s3cret", 27017); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(env)
	got := string(b)
	if strings.Contains(got, "CHANGE_ME") || !strings.Contains(got, `MONGODB_URI="mongodb://dba_exporter:s3cret@127.0.0.1:27017/admin?directConnection=true"`) ||
		!strings.Contains(got, "OPTIONS=") || !strings.HasPrefix(got, "# comment") {
		t.Fatal(got)
	}
}

func TestSeriesAndRepo(t *testing.T) {
	if !sameSeries("8.3.16", "8.3.17") || sameSeries("8.3.17", "9.0.1") {
		t.Fatal("sameSeries")
	}
	if RepoFor("8.3.17") != "mongodb83" || RepoFor("9.0.1") != "mongodb90" {
		t.Fatal("RepoFor")
	}
}
