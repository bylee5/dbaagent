//go:build windows

package winpkg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// New returns the provider for this host.
func New(p Provider) *Provider {
	p.sys = winSys{}
	return &p
}

type winSys struct{}

func (winSys) uninstallEntry(name string) (string, string, bool) {
	for _, root := range []string{`SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`} {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, root, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		subs, _ := k.ReadSubKeyNames(-1)
		k.Close()
		for _, s := range subs {
			sk, err := registry.OpenKey(registry.LOCAL_MACHINE, root+`\`+s, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			dn, _, _ := sk.GetStringValue("DisplayName")
			dv, _, _ := sk.GetStringValue("DisplayVersion")
			sk.Close()
			if strings.EqualFold(dn, name) && dv != "" {
				return dv, s, true
			}
		}
	}
	return "", "", false
}

// openRead opens a service for reading its configuration and status only.
func openRead(name string) (*mgr.Service, func(), error) {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, nil, err
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		windows.CloseServiceHandle(h)
		return nil, nil, err
	}
	sh, err := windows.OpenService(h, n, windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		windows.CloseServiceHandle(h)
		return nil, nil, err
	}
	s := &mgr.Service{Name: name, Handle: sh}
	return s, func() { s.Close(); windows.CloseServiceHandle(h) }, nil
}

func (winSys) serviceBinary(name string) string {
	s, done, err := openRead(name)
	if err != nil {
		return ""
	}
	defer done()
	c, err := s.Config()
	if err != nil {
		return ""
	}
	return c.BinaryPathName
}

func (winSys) ensureService(name, display, bin string) (bool, error) {
	m, err := mgr.Connect()
	if err != nil {
		return false, err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		s, err = m.CreateService(name, bin, mgr.Config{DisplayName: display, StartType: mgr.StartAutomatic,
			Description: "Prometheus SQL Exporter (sql_exporter), managed by dba-agent"})
		if err != nil {
			return false, fmt.Errorf("creating service %s: %w", name, err)
		}
		defer s.Close()
		_ = s.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
			{Type: mgr.ServiceRestart, Delay: 5 * time.Second}, {Type: mgr.ServiceRestart, Delay: time.Minute}}, 86400)
		return false, nil
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return false, err
	}
	was := st.State == svc.Running
	if was {
		if err := stopAndWait(s); err != nil {
			return true, err
		}
	}
	c, err := s.Config()
	if err != nil {
		return was, err
	}
	c.BinaryPathName, c.StartType = bin, mgr.StartAutomatic
	if err := s.UpdateConfig(c); err != nil {
		return was, fmt.Errorf("changing service %s: %w", name, err)
	}
	return was, nil
}

func (winSys) startService(name string) error { return control(context.Background(), "start", name) }

func (winSys) removeService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return nil // not there
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		if err := stopAndWait(s); err != nil {
			return err
		}
	}
	return s.Delete()
}

func stopAndWait(s *mgr.Service) error {
	st, err := s.Control(svc.Stop)
	if err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return fmt.Errorf("stopping %s: %w", s.Name, err)
	}
	for i := 0; i < 120 && st.State != svc.Stopped; i++ {
		time.Sleep(500 * time.Millisecond)
		if st, err = s.Query(); err != nil {
			return err
		}
	}
	if st.State != svc.Stopped {
		return fmt.Errorf("%s did not stop in 60s", s.Name)
	}
	return nil
}

func control(ctx context.Context, action, name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("service %s: %w", name, err)
	}
	defer s.Close()
	if action == "stop" || action == "restart" {
		if err := stopAndWait(s); err != nil {
			return err
		}
		if action == "stop" {
			return nil
		}
	}
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return fmt.Errorf("starting %s: %w", name, err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		switch {
		case st.State == svc.Running:
			return nil
		case st.State == svc.Stopped:
			return fmt.Errorf("%s stopped right after it started (exit code %d)", name, st.ServiceSpecificExitCode)
		case time.Now().After(deadline):
			return fmt.Errorf("%s did not start in 60s", name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Services is pkgjobs.System on Windows: the units are Windows services.
type Services struct{}

func (Services) Available() error { return nil }

var errNotWindows = errors.New("not available on Windows")

func (Services) Launch(context.Context, string, string, []string) error { return errNotWindows }
func (Services) UnitState(context.Context, string) (bool, bool, error) {
	return false, false, errNotWindows
}
func (Services) UnitLog(context.Context, string) string { return "" }
func (Services) RestartAgent(context.Context) error     { return errNotWindows }
func (Services) Control(ctx context.Context, action, unit string) error {
	return control(ctx, action, unit)
}

// EnableNow sets the service to start automatically and starts it.
func (Services) EnableNow(ctx context.Context, unit string) error {
	if err := setStart(unit, mgr.StartAutomatic); err != nil {
		return err
	}
	return control(ctx, "start", unit)
}

// DisableNow stops the service and keeps it from starting after a reboot.
func (Services) DisableNow(ctx context.Context, unit string) error {
	if err := control(ctx, "stop", unit); err != nil {
		return err
	}
	return setStart(unit, mgr.StartDisabled)
}

func (Services) UnitStatus(_ context.Context, unit string) (bool, bool) {
	s, done, err := openRead(unit)
	if err != nil {
		return false, false
	}
	defer done()
	st, err := s.Query()
	if err != nil {
		return false, false
	}
	c, err := s.Config()
	return st.State == svc.Running, err == nil && c.StartType == mgr.StartAutomatic
}

func setStart(name string, start uint32) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("service %s: %w", name, err)
	}
	defer s.Close()
	c, err := s.Config()
	if err != nil {
		return err
	}
	if c.StartType == start {
		return nil
	}
	c.StartType = start
	return s.UpdateConfig(c)
}
