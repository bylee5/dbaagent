package catalog

import "testing"

func TestRepoForVersion(t *testing.T) {
	for _, c := range []struct{ pkg, ver, want string }{
		{"mysql", "8.4.13", "mysql84"}, {"mysql", "8.4.13.1", "mysql84"}, {"mysql", "26.10.0", "mysql2610"},
		{"mongodb", "8.3.16", "mongodb83"}, {"mongodb", "9.0.1", "mongodb90"},
		{"mongosh", "2.14.0", "mongosh2"}, {"mongodb-tools", "100.12.0", "mongodb-tools100"},
		{"mysqld-exporter", "0.17.2", "mysqld-exporter0"}, {"node-exporter", "1.9.1", "node-exporter1"},
		{"datadog-agent", "7.60.0", "datadog-agent7"},
		{"mysql-shell", "8.4.4", ""}, {"unknown", "1.0", ""}, {"mysql", "x", ""},
	} {
		if got := RepoForVersion(c.pkg, c.ver); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.pkg, c.ver, got, c.want)
		}
	}
}

func TestCheckMajorPath(t *testing.T) {
	for _, c := range []struct {
		pkg, from, to string
		ok            bool
	}{
		{"mysql", "mysql84", "mysql97", true},
		{"mysql", "mysql97", "mysql2610", true},
		{"mysql", "mysql84", "mysql2610", false}, // two steps
		{"mysql", "mysql97", "mysql84", false},
		{"mongodb", "mongodb83", "mongodb90", true},
		{"mongodb", "mongodb90", "mongodb83", false},
		{"mongodb", "mongodb83", "mysql97", false},
		{"mongosh", "mongosh2", "mongosh3", true},
		{"mongosh", "mongosh2", "mongosh4", true},
		{"mongosh", "mongosh2", "mongosh2", false},
		{"mongosh", "mongosh2", "mongosh1", false},
		{"node-exporter", "node-exporter1", "node-exporter2", true},
		{"mysql-shell", "mysqlsh", "mysqlsh1", false},
		{"mongosh", "mongosh2", "node-exporter3", false},
	} {
		err := CheckMajorPath(c.pkg, c.from, c.to)
		if (err == nil) != c.ok {
			t.Errorf("%s %s → %s: %v", c.pkg, c.from, c.to, err)
		}
	}
	if NextMajor("mysql84") != "mysql97" || NextMajor("mongosh2") != "mongosh3" || NextMajor("mongodb-tools100") != "mongodb-tools101" || NextMajor("mysqlsh") != "" {
		t.Fatal("NextMajor")
	}
}

// TestXtrabackupRepos: rpmbuilder's percona-xtrabackup has one repository per MySQL major and
// moves only with MySQL; screens name it by that repository.
func TestXtrabackupRepos(t *testing.T) {
	xb, ok := PhysicalTool("mysql")
	if !ok || xb.Package != "percona-xtrabackup" || !xb.EngineMajor {
		t.Fatalf("%+v", xb)
	}
	for v, want := range map[string]string{"8.4.13": "xtrabackup84", "9.7.1": "xtrabackup97", "26.10.0": "xtrabackup2610", "x": "xtrabackup84"} {
		if got := xb.RepoFor(v); got != want {
			t.Errorf("RepoFor(%s) = %s, want %s", v, got, want)
		}
	}
	if r := RepoForVersion("percona-xtrabackup", "9.7.2.3"); r != "xtrabackup97" {
		t.Errorf("RepoForVersion: %s", r)
	}
	if r := RepoOfInstalled("percona-xtrabackup", "8.4.0.8", "xtrabackup84"); r != "xtrabackup84" {
		t.Errorf("RepoOfInstalled: %s", r)
	}
	if Package("xtrabackup97") != "percona-xtrabackup" {
		t.Errorf("Package(xtrabackup97) = %q", Package("xtrabackup97"))
	}
	if d := DisplayName("percona-xtrabackup", "xtrabackup97"); d != "xtrabackup97" {
		t.Errorf("DisplayName: %s", d)
	}
	if d := DisplayName("percona-xtrabackup", ""); d != "xtrabackup84" {
		t.Errorf("DisplayName default: %s", d)
	}
	if d := DisplayName("mongosh", "mongosh2"); d != "mongosh" {
		t.Errorf("DisplayName mongosh: %s", d)
	}
	if MajorPackage("percona-xtrabackup") {
		t.Errorf("percona-xtrabackup has a major upgrade of its own")
	}
	if err := CheckMajorPath("percona-xtrabackup", "xtrabackup84", "xtrabackup97"); err == nil {
		t.Errorf("a major move of percona-xtrabackup alone was allowed")
	}
}
