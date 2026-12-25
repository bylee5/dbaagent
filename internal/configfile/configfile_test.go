package configfile

import (
	"strings"
	"testing"
)

const cnf = `# rpmbuilder my.cnf
[client]
port = 3306
password = "s3cret#1"

[mysqld]
port                    = 3306   #기본:3306
innodb_buffer_pool_size = 1G
skip-name-resolve
Report_Password=abc
!includedir /etc/mysql/conf.d
`

func TestRedactCnf(t *testing.T) {
	r := Redact(MySQL, cnf)
	if strings.Contains(r, "s3cret") || strings.Contains(r, "abc") {
		t.Fatalf("secret left:\n%s", r)
	}
	for _, want := range []string{"password = ***\n", "Report_Password= ***\n", "port                    = 3306   #기본:3306\n", "!includedir /etc/mysql/conf.d\n"} {
		if !strings.Contains(r, want) {
			t.Errorf("missing %q in\n%s", want, r)
		}
	}
	if Redact(MySQL, r) != r {
		t.Error("redacting twice must not change the copy")
	}
	// only the secret changed: the masked copies are the same
	if SHA256(Redact(MySQL, strings.Replace(cnf, "s3cret#1", "other", 1))) != SHA256(r) {
		t.Error("a password change alone must not change the sha256")
	}
}

const conf = `# mongod.conf
storage:
  dbPath: /data/mongodb   # data
net:
  port: 27017
  bindIp: 127.0.0.1,10.0.0.5
  tls:
    certificateKeyFilePassword: "tls-secret"
security:
  keyFile: /etc/mongodb/keyfile
  ldap:
    bind: {queryUser: cn=x, queryPassword: ldap-secret}
setParameter:
  enableLocalhostAuthBypass: false
`

func TestRedactYAML(t *testing.T) {
	r := Redact(MongoDB, conf)
	if strings.Contains(r, "tls-secret") || strings.Contains(r, "ldap-secret") {
		t.Fatalf("secret left:\n%s", r)
	}
	opts, err := Options(MongoDB, r)
	if err != nil {
		t.Fatal(err)
	}
	if opts["net.tls.certificateKeyFilePassword"] != Masked || opts["security.ldap.bind.queryPassword"] != Masked ||
		opts["net.port"] != "27017" || opts["storage.dbPath"] != "/data/mongodb" {
		t.Fatalf("%v", opts)
	}
	// block style only: comments and layout stay
	plain := "net:\n  port: 27017 # p\n  tls:\n    certificateKeyFilePassword: x\n"
	if got := Redact(MongoDB, plain); got != "net:\n  port: 27017 # p\n  tls:\n    certificateKeyFilePassword: \"***\"\n" {
		t.Fatalf("%q", got)
	}
	if Redact(MongoDB, "a: [unclosed\n") != "a: [unclosed\n" {
		t.Fatal("broken YAML is kept as it is")
	}
}

func TestOptionsDiff(t *testing.T) {
	old, err := Options(MySQL, cnf)
	if err != nil {
		t.Fatal(err)
	}
	if old["[mysqld] skip_name_resolve"] != "" || old["[mysqld] port"] != "3306" || old["[client] port"] != "3306" {
		t.Fatalf("%v", old)
	}
	newCnf := strings.Replace(cnf, "innodb_buffer_pool_size = 1G", "innodb-buffer-pool-size = 2G\nmax_connections=500", 1)
	newCnf = strings.Replace(newCnf, "skip-name-resolve\n", "", 1)
	nw, _ := Options(MySQL, newCnf)
	d := Diff(old, nw)
	got := Summary(d, 10)
	want := "3 options: ~ [mysqld] innodb_buffer_pool_size=1G→2G, + [mysqld] max_connections=500, - [mysqld] skip_name_resolve"
	if got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	if s := Summary(d, 1); !strings.HasSuffix(s, "… 2 more") {
		t.Fatal(s)
	}
	if s := Summary(Diff(old, old), 5); !strings.Contains(s, "no option changed") {
		t.Fatal(s)
	}
}

func TestUnified(t *testing.T) {
	a := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\n"
	b := "a\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\n"
	got := Unified(a, b, "old", "new")
	want := "--- old\n+++ new\n@@ -1,5 +1,5 @@\n a\n-b\n+B\n c\n d\n e\n@@ -9,3 +9,4 @@\n i\n j\n k\n+l\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if Unified(a, a, "x", "y") != "" {
		t.Fatal("no difference, no output")
	}
	if got := Unified("", "x\n", "old", "new"); got != "--- old\n+++ new\n@@ -0,0 +1 @@\n+x\n" {
		t.Fatalf("%q", got)
	}
}

// TestNameMSSQL: the SQL Server settings are recorded as the virtual file mssql-config.txt
// (docs/windows-mssql.md 5.4); without a name the controller refused them.
func TestNameMSSQL(t *testing.T) {
	if Name(MSSQL) != "mssql-config.txt" || Prefix("dev", "win-db-01", MSSQL) != "backups/dev/win-db-01/mssql/config/mssql-config.txt/" {
		t.Fatal(Name(MSSQL), Prefix("dev", "win-db-01", MSSQL))
	}
}
