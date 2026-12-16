package configfile

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/catalog"
)

func TestRedactEnv(t *testing.T) {
	in := `# exporter
MONGODB_URI="mongodb://exporter:s3cret@127.0.0.1:27017/admin?authSource=admin"
export DATA_SOURCE_PASSWORD='p@ss'
API_TOKEN=abc
OPTS=--collect.all
`
	got := RedactAs(Env, catalog.DefaultSecrets, in)
	for _, leak := range []string{"s3cret", "p@ss", "abc"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked:\n%s", leak, got)
		}
	}
	for _, keep := range []string{"# exporter\n", `MONGODB_URI="mongodb://exporter:***@127.0.0.1:27017/admin?authSource=admin"`,
		"export DATA_SOURCE_PASSWORD='***'\n", "API_TOKEN=***\n", "OPTS=--collect.all\n"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("want %q in:\n%s", keep, got)
		}
	}
	opts, err := OptionsAs(Env, got)
	if err != nil || opts["OPTS"] != "--collect.all" || opts["DATA_SOURCE_PASSWORD"] != Masked {
		t.Fatalf("%v %v", opts, err)
	}
}

func TestRedactYAMLFragments(t *testing.T) {
	in := "api_key: 0123abcd\nsite: datadoghq.com\nlogs:\n  app_key: zz\n  token: \"t\"\ninstances:\n  - host: localhost\n    pass: dd\n"
	got := RedactAs(YAML, []string{"api_key", "app_key", "pass", "token"}, in)
	for _, leak := range []string{"0123abcd", "zz", `"t"`, "dd\n"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "site: datadoghq.com") {
		t.Fatal(got)
	}
	// the engines keep masking "password" only, so their copies keep their sha256
	cnf := "[client]\nuser=dba\npassword=x\ntoken=y\n"
	if Redact(MySQL, cnf) != RedactAs(INI, []string{"password"}, cnf) || !strings.Contains(Redact(MySQL, cnf), "token=y") {
		t.Fatal(Redact(MySQL, cnf))
	}
}

func TestTextAndPaths(t *testing.T) {
	if RedactAs(Text, catalog.DefaultSecrets, "password x\n") != "password x\n" {
		t.Fatal("text is not masked")
	}
	if o, err := OptionsAs(Text, "a\nb\n"); err != nil || len(o) != 0 || HasOptions(Text) {
		t.Fatal(o, err)
	}
	if p := FilePrefix("prod", "db1", "mysqld-exporter", "/etc/mysqld-exporter/my.cnf", ""); p != "backups/prod/db1/conf/mysqld-exporter/etc%2Fmysqld-exporter%2Fmy.cnf/" {
		t.Fatal(p)
	}
	if p := FilePrefix("prod", "db1", "mysql", "/etc/mysql/my.cnf", "mysql"); p != Prefix("prod", "db1", "mysql") {
		t.Fatal(p)
	}
	k := HistoryKey(FilePrefix("dev", "h", "_extra", "/etc/logrotate.d/mysql", ""), timeOf(t, "20261216T010203Z"), "0123456789")
	if PrefixOf(k) != "backups/dev/h/conf/_extra/etc%2Flogrotate.d%2Fmysql/" || PrefixOf("x/current.json") != "x/" {
		t.Fatal(PrefixOf(k))
	}
	for path, ok := range map[string]bool{"/etc/my.cnf.d/a.cnf": true, "/etc/logrotate.d/mysql": true, "/home/a/.my.cnf": false,
		"/etc/dba-agent/secrets/mysql.cnf": false, "/etc/mongodb/keyfile": false, "/etc/pki/tls/x.key": false,
		"/etc/alertmanager/slack.url": false, "/etc/prometheus/dba-sd.token": false, "/etc/../root/x": false} {
		if (Forbidden(path) == "") != ok {
			t.Errorf("%s: %q", path, Forbidden(path))
		}
	}
	for path, f := range map[string]string{"/etc/my.cnf.d/a.cnf": INI, "/etc/x/y.yml": YAML, "/etc/sysconfig/mysqld": Env, "/etc/logrotate.d/mysql": Text} {
		if catalog.ConfFormat(path) != f {
			t.Errorf("%s: %s", path, catalog.ConfFormat(path))
		}
	}
}

func timeOf(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(TimeFormat, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
