// Command dba-agent runs on every DB server (DESIGN 2).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/buildinfo"
)

// exitNoRetry tells systemd (RestartPreventExitStatus=78) not to restart the agent: the
// failure needs a human (bad config, empty or used token, revoked certificate), and restarting every
// few seconds would only repeat a request the controller will refuse. 78 is EX_CONFIG.
const exitNoRetry = 78

func main() {
	cfgPath := flag.String("config", "/etc/dba-agent/agent.yaml", "configuration file")
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Println(buildinfo.Version)
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(exitNoRetry)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("dba-agent starting", "version", buildinfo.Version, "host", cfg.Hostname, "env", cfg.Env)
	if err := agent.Run(ctx, cfg, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("agent stopped", "err", err)
		if errors.Is(err, client.ErrEnrollRejected) || errors.Is(err, client.ErrUnauthorized) || errors.Is(err, client.ErrNoToken) {
			os.Exit(exitNoRetry)
		}
		os.Exit(1)
	}
}
