//go:build windows

package inventory

import (
	"fmt"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const ntKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion`

// osRelease is the product name with its release, e.g. "Windows Server 2022 Datacenter 21H2".
// ProductName says Windows 10 on Windows 11; build 22000 and later are Windows 11.
func osRelease() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, ntKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	name, _, _ := k.GetStringValue("ProductName")
	if build, _, err := k.GetStringValue("CurrentBuildNumber"); err == nil && strings.HasPrefix(name, "Windows 10") {
		var n int
		if _, err := fmt.Sscan(build, &n); err == nil && n >= 22000 {
			name = "Windows 11" + strings.TrimPrefix(name, "Windows 10")
		}
	}
	if rel, _, err := k.GetStringValue("DisplayVersion"); err == nil && rel != "" {
		name += " " + rel
	}
	return name
}

// kernel is the build with its update revision, e.g. "10.0.20348.2849".
func kernel() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, ntKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	build, _, err := k.GetStringValue("CurrentBuildNumber")
	if err != nil {
		return ""
	}
	ubr, _, _ := k.GetIntegerValue("UBR")
	return fmt.Sprintf("10.0.%s.%d", build, ubr)
}
