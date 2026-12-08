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
	"time"

	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/server"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/mycnf"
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, closeStore, err := openStore(ctx, cfg.Store, log)
	if err != nil {
		return err
	}
	defer closeStore()
	srv, err := server.New(ctx, cfg, st, ca, log)
	if err != nil {
		return err
	}
	log.Info("dba-controller starting", "version", buildinfo.Version, "ca_fingerprint", ca.Fingerprint())
	return srv.Run(ctx)
}

func openStore(ctx context.Context, sc config.StoreConfig, log *slog.Logger) (store.Store, func(), error) {
	if sc.Type == "memory" {
		log.Warn("using in-memory store: agents, jobs and tokens are lost on restart (development only)")
		return store.NewMem(), func() {}, nil
	}
	if err := mycnf.CheckPrivate(sc.MySQLCnf); err != nil {
		return nil, nil, err
	}
	cnf, err := mycnf.Load(sc.MySQLCnf)
	if err != nil {
		return nil, nil, err
	}
	octx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	m, err := store.OpenMySQL(octx, cnf.DSN(sc.Database))
	if err != nil {
		return nil, nil, err
	}
	log.Info("metadata store ready", "database", sc.Database)
	return m, func() { m.Close() }, nil
}
