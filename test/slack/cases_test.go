package main

import (
	"os"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// Every case renders as a bar, a title and a body with chips, and none has emoji.
func TestCases(t *testing.T) {
	kinds, err := os.ReadFile("../../internal/controller/server/alert_kinds.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	sevs := map[notify.Severity]bool{}
	for _, c := range cases {
		if seen[c.Name] {
			t.Fatalf("case %s twice", c.Name)
		}
		seen[c.Name] = true
		if !strings.Contains(string(kinds), `alertKind{"`+c.Kind+`", "`+c.Title+`"`) {
			t.Fatalf("%s: the controller has no kind %q titled %q", c.Name, c.Kind, c.Title)
		}
		e := c.Event()
		sevs[e.Severity] = true
		att := notify.Payload(e)["attachments"].([]map[string]any)[0]
		title, body := att["title"].(string), att["text"].(string)
		if att["color"] != notify.Colors[e.Severity] || !strings.HasSuffix(title, "] "+c.Title) || strings.Contains(body, "%!") {
			t.Fatalf("%s: %+v", c.Name, att)
		}
		if strings.Count(body, "`") < 2 || strings.Count(body, "`")%2 != 0 {
			t.Fatalf("%s: values are not chips: %s", c.Name, body)
		}
		for _, r := range title + body + e.Text {
			if r >= 0x1F000 || (r >= 0x2600 && r <= 0x27BF) || r == 0xFE0F || r == 0x200D {
				t.Fatalf("%s: %q is an emoji or pictograph: %s", c.Name, r, title+" "+body)
			}
		}
	}
	if len(sevs) != 3 {
		t.Fatalf("severities %v: want critical, warning and info", sevs)
	}
}
