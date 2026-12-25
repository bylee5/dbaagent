package server

import (
	"html/template"
	"regexp"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

// verChip shows a version as a chip; "" shows nothing.
func verChip(v string) template.HTML {
	if v == "" {
		return ""
	}
	return template.HTML(`<span class="chip ver">` + template.HTMLEscapeString(v) + `</span>`)
}

// verToChip shows a version change as one chip "from → to", or only the side that is set.
func verToChip(from, to string) template.HTML {
	switch {
	case from == "":
		return verChip(to)
	case to == "" || to == from:
		return verChip(from)
	}
	return verChip(from + " → " + to)
}

// jobKo is a job state as the web UI shows it.
func jobKo(s api.JobState) string {
	if k, ok := map[api.JobState]string{api.JobPending: "대기", api.JobAccepted: "수락됨", api.JobPrecheck: "사전 점검",
		api.JobRunning: "실행 중", api.JobPostcheck: "사후 점검", api.JobSucceeded: "성공", api.JobFailed: "실패",
		api.JobRolledBack: "롤백됨", api.JobExpired: "만료", api.JobCanceled: "취소됨"}[s]; ok {
		return k
	}
	return string(s)
}

// backupKo is a backup status as the web UI shows it.
func backupKo(s string) string {
	if k, ok := map[string]string{"ok": "성공", "failed": "실패", "running": "진행 중", "deleted": "삭제됨",
		"auto": "자동", "manual": "수동", "logical": "논리", "physical": "물리", "native": "네이티브", "full": "전체", "incremental": "증분",
		"s3": "S3", "local": "로컬", "both": "로컬+S3", "none": "사본 없음"}[s]; ok {
		return k
	}
	return s
}

// versionToken is a version inside a label: 8.4.13, 0.1.1, 100.14.0, 2:8.4.13-1.DBA.
var versionToken = regexp.MustCompile(`\b(?:\d+:)?\d+(?:\.\d+)+(?:-[0-9A-Za-z.]+)?\b`)

// verText escapes a label and shows each version in it as a chip ("mysql 8.4.13", "agent → 0.1.1 2대").
func verText(s string) template.HTML {
	var b strings.Builder
	last := 0
	for _, m := range versionToken.FindAllStringIndex(s, -1) {
		b.WriteString(template.HTMLEscapeString(s[last:m[0]]))
		b.WriteString(string(verChip(s[m[0]:m[1]])))
		last = m[1]
	}
	b.WriteString(template.HTMLEscapeString(s[last:]))
	return template.HTML(b.String())
}

// copyLabel names a backup copy for the web: 로컬, S3, S3 archive.
func copyLabel(c api.ManifestCopy) string {
	if c.Location == api.LocationLocal {
		return "로컬"
	}
	if c.Storage == "" {
		return "S3"
	}
	return "S3 " + c.Storage
}
