package mysql

import (
	"context"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/api"
)

func TestParseCheckReport(t *testing.T) {
	out := []byte(`WARNING: Using a password on the command line interface can be insecure.
{
    "serverAddress": "/tmp/mysql.sock",
    "serverVersion": "8.4.13 - Source distribution",
    "targetVersion": "9.7.0",
    "errorCount": 1,
    "warningCount": 1,
    "noticeCount": 1,
    "summary": "1 errors were found.",
    "checksPerformed": [
        {"id": "removedSysVars", "title": "Removed system variables", "status": "OK",
         "detectedProblems": [{"level": "Error", "dbObject": "query_cache_size", "description": "removed in 9.0"}]},
        {"id": "deprecatedDefaultAuth", "title": "Deprecated default authentication", "status": "OK",
         "detectedProblems": [{"level": "Warning", "dbObject": "default_authentication_plugin", "description": ""},
                              {"level": "Notice", "dbObject": "x", "description": "y"}]},
        {"id": "clean", "title": "Clean", "status": "OK", "detectedProblems": []}
    ]
}`)
	var r checkReport
	if err := parseCheckReport(out, &r); err != nil {
		t.Fatal(err)
	}
	if r.ErrorCount != 1 || len(r.Checks) != 3 || r.Checks[0].DetectedProblems[0].DbObject != "query_cache_size" {
		t.Fatalf("%+v", r)
	}
	if checkerVersion("9.7.4.1") != "9.7.4" || checkerVersion("26.10.0") != "26.10.0" {
		t.Fatal("checkerVersion")
	}
	if err := parseCheckReport([]byte("Access denied"), &r); err == nil {
		t.Fatal("no JSON accepted")
	}
}

// MajorCheck of a host the agent does not manage stops at the first finding.
func TestMajorCheckUnmanaged(t *testing.T) {
	h := Major{Engine: &Engine{Paths: Paths{Secrets: t.TempDir() + "/none.cnf"}}}
	var got []string
	h.MajorCheck(context.Background(), majorTarget(), func(level, code, msg string) { got = append(got, level+" "+code) })
	if strings.Join(got, ",") != api.FindingBlock+" managed" {
		t.Fatalf("%v", got)
	}
}

func majorTarget() major.Target {
	return major.Target{Program: "mysql", Package: "mysql", FromRepo: "mysql84", ToRepo: "mysql97"}
}

func TestPluginLibs(t *testing.T) {
	in := "[mysqld]\nplugin-load-add = server_audit.so\n[client]\nplugin-load-add = x.so\n[mysqld]\nplugin_load = \"a=one.so;two.so\"\nplugin-load-add=server_audit.so\n"
	if got := pluginLibs(in); strings.Join(got, ",") != "server_audit.so,one.so,two.so" {
		t.Fatalf("libs %v", got)
	}
}
