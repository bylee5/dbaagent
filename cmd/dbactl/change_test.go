package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/change"
)

// TestItemRoundTrip: the command the web review shows (change.Command) reads back as the
// same items, epochs and repositories included.
func TestItemRoundTrip(t *testing.T) {
	items := []api.ChangeItem{
		{Program: "node_exporter", Action: "install", Version: "2:1.8.2-1.DBA"},
		{Program: "mysqld_exporter", Action: "stop"},
		{Program: "mongodb", Action: "install", Version: "8.3.16", Repo: "mongodb83"},
		{Program: "mysql", Action: "install", Repo: "mysql97"},
	}
	cmd := change.Command("db-stg-01", "now", items)
	var got []api.ChangeItem
	for _, f := range strings.Fields(cmd) {
		if strings.Contains(f, ":") {
			it, err := parseItem(f, false)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, it)
		}
	}
	if !reflect.DeepEqual(got, items) {
		t.Errorf("%s\n got %+v\nwant %+v", cmd, got, items)
	}
	for _, bad := range []string{"mysql", ":update", "mysql:update@"} {
		if _, err := parseItem(bad, false); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
