// Command dba-agent runs on every DB server (DESIGN 2). On Windows it also runs as the
// Windows service dba-agent (docs/windows-mssql.md 3.1).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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
	cfgPath := flag.String("config", config.DefaultPath, "configuration file")
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Println(buildinfo.Version)
		return
	}
	if ok, code := runService(*cfgPath); ok {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, *cfgPath, os.Stdout))
}

// run loads the configuration and runs the agent until ctx ends; it returns the exit code.
func run(ctx context.Context, cfgPath string, out io.Writer) int {
	log := slog.New(slog.NewJSONHandler(out, nil))
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Error("config", "err", err)
		return exitNoRetry
	}
	log.Info("dba-agent starting", "version", buildinfo.Version, "host", cfg.Hostname, "env", cfg.Env)
	if err := agent.Run(ctx, cfg, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("agent stopped", "err", err)
		if errors.Is(err, client.ErrEnrollRejected) || errors.Is(err, client.ErrUnauthorized) || errors.Is(err, client.ErrNoToken) {
			return exitNoRetry
		}
		return 1
	}
	return 0
}
