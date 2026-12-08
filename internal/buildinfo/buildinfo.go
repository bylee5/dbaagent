// Package buildinfo exposes the version stamped at link time:
//
//	go build -ldflags "-X github.com/bylee5/dbaagent/internal/buildinfo.Version=1.2.3"
package buildinfo

// Version is overwritten by -ldflags at build time.
var Version = "0.0.0-dev"
