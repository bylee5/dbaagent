package pkgmgr

import (
	"fmt"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

// CompatRule returns the rule for version of pkg: the longest series that is the version or a
// dotted prefix of it ("8.4" matches 8.4.13 but not 8.40.1), else the "*" rule.
func CompatRule(rules []api.CompatRule, pkg, version string) (api.CompatRule, bool) {
	var best api.CompatRule
	found := false
	for _, r := range rules {
		if r.ServerPackage != pkg {
			continue
		}
		if r.Series == api.CompatAny {
			if !found {
				best, found = r, true
			}
			continue
		}
		if version == r.Series || strings.HasPrefix(version, r.Series+".") {
			if !found || best.Series == api.CompatAny || len(r.Series) > len(best.Series) {
				best, found = r, true
			}
		}
	}
	return best, found
}

// MinTool is the oldest tool version the rule accepts for a server version: the rule's own
// minimum, or the server's x.y.z (8.4.13.1, an emergency release, needs a Shell >= 8.4.13).
func MinTool(r api.CompatRule, serverVersion string) string {
	if r.MinToolVersion != "" {
		return r.MinToolVersion
	}
	parts := strings.Split(serverVersion, ".")
	if len(parts) > 3 {
		parts = parts[:3]
	}
	return strings.Join(parts, ".")
}

// EvaluateCompat decides whether server can be backed up with one of tools (the builds in the
// rule's tool repository plus any installed one).
func EvaluateCompat(r api.CompatRule, server NEVRA, tools []NEVRA) api.BackupCompat {
	min := MinTool(r, server.Version)
	res := api.BackupCompat{Need: fmt.Sprintf("%s >= %s from %s", r.ToolPackage, min, r.ToolRepo)}
	var best *NEVRA
	for i := range tools {
		t := tools[i]
		if t.Name != r.ToolPackage || Vercmp(t.Version, min) < 0 {
			continue
		}
		if best == nil || CompareEVR(t, *best) > 0 {
			best = &t
		}
	}
	if best == nil {
		res.Reason = "no " + res.Need
		return res
	}
	res.OK, res.Tool = true, best.Name+"-"+best.EVR()
	return res
}
