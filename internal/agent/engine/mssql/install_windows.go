//go:build windows

package mssql

import (
	"fmt"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// setTCPPort turns TCP on with a fixed port for every address (IPAll) of an instance; the
// service reads it at its next start (docs/mssql-install.md 4.2 CONFIGURE).
func setTCPPort(instance string, port int) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sqlKey+`\Instance Names\SQL`, registry.QUERY_VALUE)
	if err != nil {
		return fmt.Errorf("instance names: %w", err)
	}
	id, _, err := k.GetStringValue(instance)
	k.Close()
	if err != nil {
		return fmt.Errorf("instance %s is not in the registry: %w", instance, err)
	}
	tcp := sqlKey + `\` + id + `\MSSQLServer\SuperSocketNetLib\Tcp`
	t, err := registry.OpenKey(registry.LOCAL_MACHINE, tcp, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("%s: %w", tcp, err)
	}
	err = t.SetDWordValue("Enabled", 1)
	t.Close()
	if err != nil {
		return err
	}
	all, err := registry.OpenKey(registry.LOCAL_MACHINE, tcp+`\IPAll`, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("%s\\IPAll: %w", tcp, err)
	}
	defer all.Close()
	if err := all.SetStringValue("TcpPort", strconv.Itoa(port)); err != nil {
		return err
	}
	return all.SetStringValue("TcpDynamicPorts", "")
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// physicalMemoryMB is the installed memory (GlobalMemoryStatusEx), 0 when unknown.
func physicalMemoryMB() int {
	m := memoryStatusEx{}
	m.Length = uint32(unsafe.Sizeof(m))
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")
	if r, _, _ := proc.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0
	}
	return int(m.TotalPhys >> 20)
}
