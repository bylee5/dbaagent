package postgresql

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestConfigApplyParse(t *testing.T) {
	h := ConfigApply{}
	job := func(p string) api.Job { return api.Job{Params: json.RawMessage(p)} }
	if _, err := h.parse(job(`{"engine":"postgresql","set":{"work_mem":"8MB","pg_stat_statements.max":"5000"}}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"engine":"mysql","set":{"work_mem":"8MB"}}`,
		`{"engine":"postgresql","set":{}}`,
		`{"engine":"postgresql","set":{"archive_command":"true"}}`,
		`{"engine":"postgresql","set":{"log_line_prefix":"%m "}}`,
		`{"engine":"postgresql","set":{"Work-Mem":"8MB"}}`,
		`{"engine":"postgresql","set":{"work_mem":"8MB\nport = 1"}}`,
	} {
		if _, err := h.parse(job(bad)); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func TestConfigApplyText(t *testing.T) {
	got := ConfigApplyText(map[string]string{"work_mem": "4MB", "search_path": "a, b"},
		map[string]string{"work_mem": "8MB", "application_name": "it's"}, "J1")
	want := "# written by dba-agent config_apply (last J1): settings applied with config_apply\n" +
		"application_name = 'it''s'\nsearch_path = 'a, b'\nwork_mem = '8MB'\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if p := ParseConf(got); p["application_name"] != "it's" || p["work_mem"] != "8MB" {
		t.Fatalf("round trip: %v", p)
	}
}

func TestCheckFileSettings(t *testing.T) {
	ours := "/etc/postgresql/conf.d/zz-config-apply.conf"
	rows := []FileSetting{
		{File: "/etc/postgresql/postgresql.conf", Name: "shared_buffers", Context: "postmaster", Applied: false},
		{File: "/etc/postgresql/postgresql.conf", Name: "max_connections", Context: "postmaster",
			Error: "setting could not be applied"}, // someone else's pending change: not ours
		{File: ours, Name: "shared_buffers", Context: "postmaster", Error: "setting could not be applied"},
		{File: ours, Name: "work_mem", Context: "user", Applied: true},
		{File: ours, Name: "geqo", Context: "user", Applied: false},
		{File: "/var/lib/pgsql/data/postgresql.auto.conf", Name: "geqo", Context: "user", Applied: true},
	}
	c := CheckFileSettings(rows, ours, map[string]bool{"shared_buffers": true, "work_mem": true, "geqo": true})
	if !reflect.DeepEqual(c.restart, []string{"shared_buffers"}) || len(c.bad) != 0 ||
		len(c.hidden) != 1 || !strings.Contains(c.hidden[0], "postgresql.auto.conf") {
		t.Fatalf("%+v", c)
	}
	c = CheckFileSettings([]FileSetting{{File: ours, Name: "work_mem", Context: "user",
		Error: `invalid value for parameter "work_mem": "8XB"`}}, ours, map[string]bool{"work_mem": true})
	if len(c.bad) != 1 || len(c.restart) != 0 {
		t.Fatalf("%+v", c)
	}
}

func TestSameSetting(t *testing.T) {
	for _, c := range []struct {
		running, want string
		same          bool
	}{
		{"8MB", "8MB", true}, {"8MB", "8192kB", true}, {"1GB", "1024MB", true}, {"500ms", "500ms", true},
		{"1s", "1000ms", true}, {"5min", "300s", true}, {"on", "true", true}, {"off", "0", true},
		{"500", "500", true}, {"8MB", "16MB", false}, {"\"$user\", public", "\"$user\",public", true},
		{"scram-sha-256", "md5", false},
	} {
		if got := sameSetting(c.running, c.want); got != c.same {
			t.Errorf("sameSetting(%q, %q) = %v", c.running, c.want, got)
		}
	}
}

func TestWithBaseUnit(t *testing.T) {
	for _, c := range [][3]string{{"500", "ms", "500ms"}, {"1024", "8kB", "8192kB"}, {"8MB", "kB", "8MB"},
		{"on", "", "on"}, {"60", "s", "60s"}} {
		if got := withBaseUnit(c[0], c[1]); got != c[2] {
			t.Errorf("withBaseUnit(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	if !sameSetting("8MB", withBaseUnit("1024", "8kB")) {
		t.Error("shared_buffers 1024 pages is 8MB")
	}
}
