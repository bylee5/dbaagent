//go:build windows

package main

import (
	"context"
	"path/filepath"

	"golang.org/x/sys/windows/svc"
)

// serviceName is the Windows service install-dba-agent.ps1 registers (docs/windows-mssql.md 3.1).
const serviceName = "dba-agent"

// logDir is where the service writes its log: a service has no console.
var logDir = filepath.Join(`C:\ProgramData\dba-agent`, "logs")

// runService runs the agent under the service control manager when started by it.
func runService(cfgPath string) (bool, int) {
	is, err := svc.IsWindowsService()
	if err != nil || !is {
		return false, 0
	}
	h := &handler{cfgPath: cfgPath}
	if err := svc.Run(serviceName, h); err != nil {
		return true, 1
	}
	return true, h.code
}

type handler struct {
	cfgPath string
	code    int
}

// Execute starts the agent and stops it on Stop or Shutdown. A non-zero exit code makes the
// service's recovery actions start it again (sc.exe failureflag 1, set by the install script).
func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	w := newRotating(filepath.Join(logDir, "dba-agent.log"), 10<<20, 5)
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- run(ctx, h.cfgPath, w) }()
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				st <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				st <- svc.Status{State: svc.StopPending}
				cancel()
				h.code = <-done
				return false, 0
			}
		case h.code = <-done:
			if h.code == 0 || h.code == exitNoRetry {
				// exitNoRetry needs a human (bad config, used token): a clean stop keeps the
				// recovery actions from starting it again every few seconds, like systemd's
				// RestartPreventExitStatus
				return false, 0
			}
			// ERROR_SERVICE_SPECIFIC_ERROR with the agent's code: recovery restarts it
			return true, uint32(h.code)
		}
	}
}
