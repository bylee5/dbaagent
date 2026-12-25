//go:build windows

package mssql

import (
	"errors"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const sqlKey = `SOFTWARE\Microsoft\Microsoft SQL Server`

// FindInstances lists the SQL Server database engine instances in the registry with their
// service state (docs/windows-mssql.md 3.4).
func FindInstances() ([]Found, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sqlKey+`\Instance Names\SQL`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer k.Close()
	names, err := k.ReadValueNames(0)
	if err != nil {
		return nil, err
	}
	var out []Found
	for _, n := range names {
		id, _, err := k.GetStringValue(n)
		if err != nil {
			continue
		}
		f := Found{Name: n, ID: id, Service: "MSSQL$" + n}
		if strings.EqualFold(n, DefaultInstance) {
			f.Name, f.Service = DefaultInstance, DefaultInstance
		}
		readSetup(&f)
		f.Running, f.ServiceSet = serviceRunning(f.Service)
		out = append(out, f)
	}
	return out, nil
}

func readSetup(f *Found) {
	base := sqlKey + `\` + f.ID
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, base+`\Setup`, registry.QUERY_VALUE); err == nil {
		f.Version, _, _ = k.GetStringValue("PatchLevel")
		if f.Version == "" {
			f.Version, _, _ = k.GetStringValue("Version")
		}
		f.Edition, _, _ = k.GetStringValue("Edition")
		f.DataRoot, _, _ = k.GetStringValue("SQLDataRoot")
		k.Close()
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, base+`\MSSQLServer`, registry.QUERY_VALUE); err == nil {
		f.BackupDir, _, _ = k.GetStringValue("BackupDirectory")
		k.Close()
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, base+`\MSSQLServer\SuperSocketNetLib\Tcp`, registry.QUERY_VALUE); err == nil {
		on, _, _ := k.GetIntegerValue("Enabled")
		f.TCP = on == 1
		k.Close()
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, base+`\MSSQLServer\SuperSocketNetLib\Tcp\IPAll`, registry.QUERY_VALUE); err == nil {
		f.Port = firstPort(k, "TcpPort")
		if f.Port == 0 {
			f.Port = firstPort(k, "TcpDynamicPorts")
		}
		k.Close()
	}
}

// firstPort reads a port list value ("1433" or "1433,1434").
func firstPort(k registry.Key, name string) int {
	v, _, err := k.GetStringValue(name)
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(v, ",", 2)[0]))
	return p
}

// serviceRunning asks the service manager with the least access that answers.
func serviceRunning(name string) (running, ok bool) {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, false
	}
	m := &mgr.Mgr{Handle: h}
	defer m.Disconnect()
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, false
	}
	sh, err := windows.OpenService(h, p, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false, false
	}
	s := &mgr.Service{Name: name, Handle: sh}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return false, false
	}
	return st.State == svc.Running, true
}
