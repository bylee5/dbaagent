// Package web holds the web UI's templates and static files (docs/webui.md 3.2). The
// handlers live in package server, next to the operator API they reuse.
package web

import (
	"embed"
	"io/fs"
)

//go:embed templates/*.html
var templates embed.FS

//go:embed static
var static embed.FS

// Scripts are the page scripts in load order: core.js (helpers every other file uses) first,
// then one file per part of the UI (docs/webui.md 3.2). Every app page loads them all.
var Scripts = []string{"core.js", "jobs.js", "backup.js", "servers.js", "packages.js", "monitor.js", "mssql.js"}

// Templates returns the page templates.
func Templates() fs.FS { return templates }

// Static returns the files served under /static/.
func Static() fs.FS {
	sub, err := fs.Sub(static, "static")
	if err != nil {
		panic(err)
	}
	return sub
}
