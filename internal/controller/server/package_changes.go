package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// pkgChangingJobs are the jobs that install, update or remove packages: a package change found
// while one of them ran on the server is the job's. Any other change is manual (DESIGN 9.6).
var pkgChangingJobs = map[string]bool{
	"install": true, "update": true, "engine_remove": true, "major_upgrade": true,
	"restore": true, "restore_test": true,
	"exporter_install": true, "exporter_update": true, "exporter_remove": true,
	"tool_install": true, "tool_update": true, "tool_remove": true,
	"agent_update": true, "mssql_install": true, "mssql_patch": true,
}

// packageJobSlack is how long before the last inventory a package job may have finished and
// still own a change: the agent reports its inventory a little after the job ends.
const packageJobSlack = time.Minute

// PackageChange is one tracked package that changed between two inventories.
type PackageChange struct {
	Package string `json:"package"`
	From    string `json:"from,omitempty"` // "" = installed
	To      string `json:"to,omitempty"`   // "" = removed
}

func (c PackageChange) String() string {
	switch {
	case c.From == "":
		return c.Package + " 설치 " + shortEVR(c.To)
	case c.To == "":
		return c.Package + " 삭제(이전 " + shortEVR(c.From) + ")"
	}
	return c.Package + " " + shortEVR(c.From) + " -> " + shortEVR(c.To)
}

// Chips is String with the package and its versions as Slack chips.
func (c PackageChange) Chips() string {
	switch {
	case c.From == "":
		return notify.Chip(c.Package) + " 설치 " + notify.Chip(shortEVR(c.To))
	case c.To == "":
		return notify.Chip(c.Package) + " 삭제(이전 " + notify.Chip(shortEVR(c.From)) + ")"
	}
	return notify.Chip(c.Package) + " " + notify.Chip(shortEVR(c.From)) + " -> " + notify.Chip(shortEVR(c.To))
}

// packageChanges compares the tracked packages of two inventories, by package name.
func packageChanges(prev, cur *api.Inventory) []PackageChange {
	// no package at all is a failed read (the agent's own package is always there), not a removal
	if prev == nil || cur == nil || len(cur.Packages) == 0 {
		return nil
	}
	evr := func(inv *api.Inventory) map[string]string {
		m := map[string]string{}
		for _, p := range inv.Packages {
			m[p.Name] = p.EVR
		}
		return m
	}
	old, now := evr(prev), evr(cur)
	var out []PackageChange
	for name, v := range now {
		if old[name] != v {
			out = append(out, PackageChange{Package: name, From: old[name], To: v})
		}
	}
	for name, v := range old {
		if _, ok := now[name]; !ok {
			out = append(out, PackageChange{Package: name, From: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Package < out[j].Package })
	return out
}

// packageJobsSince are the package jobs of the agent that ran in the window: started, and
// not finished before since.
func packageJobsSince(jobs []api.Job, since time.Time) []string {
	var ids []string
	for _, j := range jobs {
		if !pkgChangingJobs[j.Type] || j.StartedAt == nil {
			continue
		}
		if j.FinishedAt != nil && j.FinishedAt.Before(since) {
			continue
		}
		ids = append(ids, j.ID)
	}
	sort.Strings(ids)
	return ids
}

// packageAlerts records the tracked packages that changed since the agent's last inventory in
// the audit log (package.changed) and sends Slack for a manual change: one no package job
// accounts for. prod is a warning, the other envs info, like a manual conf change.
func (s *Server) packageAlerts(ctx context.Context, a api.Agent, prev, cur *api.Inventory) {
	changes := packageChanges(prev, cur)
	if len(changes) == 0 {
		return
	}
	since := s.now().Add(-10 * time.Minute) // no last report time: the inventory interval and more
	if a.InventoryAt != nil {
		since = a.InventoryAt.Add(-packageJobSlack)
	}
	jobs, err := s.store.ListJobs(ctx, store.JobFilter{AgentID: a.ID, Limit: 50})
	if err != nil {
		s.log.Warn("package changes: jobs not read, taken as manual", "host", a.Hostname, "err", err)
	}
	ids := packageJobsSince(jobs, since)
	by := "manual"
	if len(ids) > 0 {
		by = "job"
	}
	s.audit(ctx, "agent:"+a.Hostname, "package.changed", a.Hostname, a.Env,
		map[string]any{"by": by, "job_ids": ids, "changes": changes})
	if by != "manual" {
		return
	}
	text, chips := make([]string, len(changes)), make([]string, len(changes))
	for i, c := range changes {
		text[i], chips[i] = c.String(), c.Chips()
	}
	sev := notify.Info
	if a.Env == api.EnvProd {
		sev = notify.Warning
	}
	s.sendAlert(notify.Event{Env: a.Env, Host: a.Hostname, Subject: a.Hostname + " " + strings.Join(text, "; "), Severity: sev, Kind: kPackageManual.Key, Title: kPackageManual.Title,
		Text: fmt.Sprintf("dba-agent 실행 없이 패키지가 바뀌었습니다.\n서버: %s\n패키지: %s", a.Hostname, strings.Join(text, "; ")),
		Body: fmt.Sprintf("dba-agent 실행 없이 패키지가 바뀌었습니다.\n서버: %s\n패키지: %s", notify.Chip(a.Hostname), strings.Join(chips, "; "))})
}
