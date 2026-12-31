package server

import (
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/change"
)

// The package view of the server list (docs/package-view.md 3): one column per package we
// manage, installed or not. A cell comes from change.Programs, the same list the server
// edit page offers, so "installable" and "not applicable" mean the same on both pages.

// Cell states; the package filter (pst) takes them, and "installed" also matches the
// installed states below it.
const (
	cellInstalled = "installed"
	cellUpdate    = "update"  // installed, the repository has a newer build
	cellStopped   = "stopped" // stopped on purpose (server edit)
	cellDown      = "down"    // installed, its service is not running
	cellMissing   = "missing" // not installed, can be
	cellNA        = "na"      // does not belong on this server
)

var cellStateLabels = []struct{ Value, Label string }{
	{cellInstalled, "설치됨"}, {cellUpdate, "업데이트 있음"}, {cellMissing, "미설치"},
	{cellStopped, "중지됨"}, {cellDown, "멈춤"}, {cellNA, "해당 없음"},
}

type pkgGroup struct {
	Label string
	Span  int
}

type pkgColumn struct {
	Key, Label, Group string
}

// packageColumns are the columns in order: each engine (a host may run both), the agent,
// each engine's tools and those of no engine, the exporters.
// pageEngines are the engines the package pages show: the ones server changes install, and
// mssql, which the mssql patch and install cards handle (docs/mssql-patch.md, mssql-install.md).
var pageEngines = append(append([]string(nil), change.Engines...), api.EngineMSSQL)

func packageColumns() []pkgColumn {
	var cols []pkgColumn
	for _, e := range pageEngines {
		cols = append(cols, pkgColumn{Key: e, Label: e, Group: "엔진"})
	}
	cols = append(cols, pkgColumn{Key: catalog.AgentPackage, Label: "agent", Group: "agent"})
	for _, e := range append(append([]string(nil), pageEngines...), "") { // "": the tools of no engine (aws-cli-v2)
		for _, t := range catalog.Tools {
			if t.Engine == e {
				cols = append(cols, pkgColumn{Key: t.Package, Label: pkgName(t.Package, ""), Group: "도구"})
			}
		}
	}
	// exporters first, then the monitoring agents: one header group each (datadog-agent sits
	// between the Linux and Windows exporters in the catalog)
	for _, monitor := range []bool{false, true} {
		for _, x := range catalog.Exporters {
			if x.Monitor != monitor {
				continue
			}
			group := "exporter"
			if x.Monitor {
				group = "모니터링"
			}
			cols = append(cols, pkgColumn{Key: x.Name, Label: x.Name, Group: group})
		}
	}
	return cols
}

type pkgCell struct {
	Key, State      string
	Text, Title     string
	Class           string
	Href            string
	Installed, Next string // short versions
}

func (c pkgCell) is(state string) bool {
	if state == cellInstalled {
		return c.State == cellInstalled || c.State == cellUpdate || c.State == cellStopped || c.State == cellDown
	}
	return c.State == state
}

// CSV is the cell in the CSV download: the installed version, or the state.
func (c pkgCell) CSV() string {
	switch c.State {
	case cellNA:
		return ""
	case cellMissing:
		return "missing"
	}
	out := c.Installed
	switch c.State {
	case cellUpdate:
		out += " -> " + c.Next
	case cellStopped, cellDown:
		out += " (" + c.State + ")"
	}
	return out
}

func cellOf(row serverRow, key string) pkgCell {
	for _, c := range row.Packages {
		if c.Key == key {
			return c
		}
	}
	return pkgCell{Key: key, State: cellNA}
}

// programCells are the cells of every program of the host, by program name (mysql,
// mongodb, dba-agent, tools, exporters). Programs that do not belong on the host are left
// out (not applicable).
func programCells(a api.Agent, canEdit bool) map[string]pkgCell {
	href := func(name string) string {
		if canEdit {
			return "/servers/" + a.Hostname + "/edit#p-" + name
		}
		return "/servers/" + a.Hostname
	}
	out := map[string]pkgCell{}
	for _, p := range change.Programs(a) {
		c := pkgCell{Key: p.Name, Href: href(p.Name)}
		if p.Installed == "" {
			c.State, c.Class, c.Text, c.Title = cellMissing, "avail", "○", p.Name+" 설치 가능"
			if p.Latest != "" {
				c.Next = shortEVR(p.Latest)
				c.Text += " " + c.Next
				c.Title += " (저장소 최신 " + p.Latest + ")"
			}
			out[p.Name] = c
			continue
		}
		c.Installed = shortEVR(p.Installed)
		c.Text, c.Title, c.State = c.Installed, p.Name+" "+p.Installed, cellInstalled
		service := change.ServiceKind(p.Kind)
		switch {
		case p.Stopped:
			c.State, c.Class, c.Text = cellStopped, "off", c.Installed+" 중지됨"
			c.Title += " · 서버 수정으로 중지함"
		case service && !p.Active:
			c.State, c.Class, c.Text = cellDown, "bad", c.Installed+" 멈춤"
			c.Title += " · 서비스가 멈춰 있음"
		case p.Latest != "" && pkgmgr.Vercmp(p.Installed, p.Latest) < 0:
			c.State, c.Class, c.Next = cellUpdate, "warn", shortEVR(p.Latest)
			c.Text += " ↑"
			c.Title += " → 저장소 최신 " + p.Latest
		}
		out[p.Name] = c
	}
	return out
}

func naCell(key, label string) pkgCell {
	return pkgCell{Key: key, State: cellNA, Text: "·", Class: "na", Title: label + ": 이 서버에 맞지 않음"}
}

// packageCells are the cells of the server list's package view, in packageColumns order.
func packageCells(a api.Agent, canEdit bool) []pkgCell {
	cells := programCells(a, canEdit)
	var out []pkgCell
	for _, col := range packageColumns() {
		c, ok := cells[col.Key]
		if !ok {
			c = naCell(col.Key, col.Label)
		}
		c.Key = col.Key
		out = append(out, c)
	}
	return out
}

// agentNewest is the newest agent the host could run: the fleet's (or the controller's
// release) or its repository's.
func agentNewest(a api.Agent, fleet string) string {
	newest := fleet
	if p := packageOf(a.Inventory, catalog.AgentPackage); p != nil && p.Latest != "" {
		if v := shortEVR(p.Latest); newest == "" || pkgmgr.Vercmp(v, newest) > 0 {
			newest = v
		}
	}
	return newest
}

// agentCellUpdate marks the agent cell as updatable the way the status view does.
func agentCellUpdate(c pkgCell, version, newest string) pkgCell {
	if c.is(cellInstalled) && version != "" && c.Installed != "" && version != c.Installed {
		// the binary was replaced without the rpm: the cell shows the rpm, says what runs
		c.Class = "warn"
		c.Text += " (실행 " + version + ")"
		c.Title += " · 실행 중인 agent " + version + ": rpm 없이 바이너리를 바꿈"
	}
	if c.State == cellInstalled && newest != "" && version != "" && pkgmgr.Vercmp(version, newest) < 0 {
		c.State, c.Class, c.Next = cellUpdate, "warn", newest
		c.Text += " ↑"
		c.Title += " → " + newest
	}
	return c
}
