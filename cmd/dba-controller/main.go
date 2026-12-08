// Command dba-controller is the central API, scheduler and CA (DESIGN 2).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/server"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

func main() {
	cfgPath := flag.String("config", "/etc/dba-controller/controller.yaml", "configuration file")
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Println(buildinfo.Version)
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(*cfgPath, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("controller stopped", "err", err)
		os.Exit(1)
	}
}

func run(cfgPath string, log *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if cfg.InsecureDevOperator != "" {
		if runtime.GOOS == "linux" {
			log.Warn("insecure_dev_operator is ignored on Linux; operators are identified by SO_PEERCRED")
		} else {
			log.Warn("DEVELOPMENT MODE: every dbactl caller is treated as " + cfg.InsecureDevOperator)
		}
	}
	ca, err := pki.LoadOrCreate(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("CA: %w", err)
	}
	// M1: in-memory store. The MySQL store (migrations/0001_init.sql) replaces it next.
	log.Warn("using in-memory store: agents, jobs and tokens are lost on restart")
	st := store.NewMem()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := server.New(ctx, cfg, st, ca, log)
	if err != nil {
		return err
	}
	log.Info("dba-controller starting", "version", buildinfo.Version, "ca_fingerprint", ca.Fingerprint())
	return srv.Run(ctx)
}
