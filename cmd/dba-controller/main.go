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
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/server"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/vault"
	"github.com/bylee5/dbaagent/internal/mycnf"
	"github.com/bylee5/dbaagent/internal/termpass"
)

func main() {
	cfgPath := flag.String("config", "/etc/dba-controller/controller.yaml", "configuration file")
	version := flag.Bool("version", false, "print version and exit")
	restoreKeys := flag.String("restore-keys", "", "restore key files from a `dbactl vault export` backup and exit")
	restoreRoot := flag.String("restore-root", "/", "with -restore-keys: write files under this directory")
	force := flag.Bool("force", false, "with -restore-keys: overwrite existing files")
	flag.Parse()
	if *version {
		fmt.Println(buildinfo.Version)
		return
	}
	if *restoreKeys != "" {
		if err := restore(*restoreKeys, *restoreRoot, *force); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// the store and the vault first: a rebuilt controller started before its key backup was
	// restored must stop without creating anything (a new CA would cut off every agent)
	st, closeStore, err := openStore(ctx, cfg.Store, log)
	if err != nil {
		return err
	}
	defer closeStore()
	v, err := server.OpenVault(ctx, cfg, st)
	if err != nil {
		return err
	}
	if v.Sealed() {
		// docs/credential-reset.md 4: secrets, web logins and alerts wait for the passphrase
		log.Warn("vault is sealed: run dbactl vault unseal (secret reads and writes, web logins and Slack alerts are refused until then)",
			"key_file", cfg.MasterKeyFile+".sealed")
	}
	if !pki.Exists(cfg.StateDir) {
		agents, err := st.ListAgents(ctx)
		if err != nil {
			return err
		}
		if len(agents) > 0 {
			return fmt.Errorf("CA: %s has no CA but %d agent(s) are enrolled with one; restore it from the key backup (dba-controller -restore-keys) instead of creating a new CA", cfg.StateDir, len(agents))
		}
	}
	ca, err := pki.LoadOrCreate(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("CA: %w", err)
	}
	log.Info("vault ready", "master_key", cfg.MasterKeyFile, "key_id", v.ID())
	srv, err := server.New(ctx, cfg, st, ca, v, log)
	if err != nil {
		return err
	}
	if ch := cfg.Slack.BotChannels; len(ch) > 0 {
		if err := notify.CheckChannels(ch); err != nil {
			return fmt.Errorf("slack.bot_channels: %w", err)
		}
		sl := notify.NewSlackBot(ch, notify.Bot{Token: srv.SlackBotToken}, log)
		startSlack(ctx, cfg, srv, sl, log)
		defer func() { <-sl.Done() }()
		srv.SetNotifier(sl)
		log.Info("slack notifications enabled (bot token)", "channels", len(ch))
	} else if path := cfg.Slack.WebhooksFile; path != "" {
		if err := mycnf.CheckPrivate(path); err != nil { // webhook URLs are credentials
			return err
		}
		hooks, err := notify.LoadWebhooks(path)
		if err != nil {
			return err
		}
		sl := notify.NewSlack(hooks, log)
		startSlack(ctx, cfg, srv, sl, log)
		defer func() { <-sl.Done() }() // flush queued notifications on shutdown
		srv.SetNotifier(sl)
		log.Info("slack notifications enabled", "channels", len(hooks))
	} else {
		log.Warn("slack.webhooks_file and slack.bot_channels not set: job failures and offline agents are only logged")
	}
	if p := cfg.Prometheus; p.Listen != "" {
		if err := mycnf.CheckPrivate(p.TokenFile); err != nil {
			return err
		}
		b, err := os.ReadFile(p.TokenFile)
		if err != nil {
			return err
		}
		tok := strings.TrimSpace(string(b))
		if len(tok) < 32 {
			return fmt.Errorf("%s: the token must be at least 32 characters (openssl rand -hex 32)", p.TokenFile)
		}
		srv.SetPrometheusToken(tok)
	}
	log.Info("dba-controller starting", "version", buildinfo.Version, "ca_fingerprint", ca.Fingerprint())
	return srv.Run(ctx)
}

// startSlack starts delivery and, with slack.socket_mode, the connection that receives the
// choices made under the alerts (DESIGN 9.7).
func startSlack(ctx context.Context, cfg config.Config, srv *server.Server, sl *notify.Slack, log *slog.Logger) {
	if sl.Interactive = cfg.Slack.SocketMode; sl.Interactive {
		k := &notify.Socket{Token: srv.SlackAppToken, On: srv.SlackChoice, Slack: sl, Log: log}
		go k.Run(ctx)
	}
	go sl.Run(ctx)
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

// restore writes the files of a key backup (master key, CA, metadata DB credentials) back,
// e.g. on a rebuilt controller before its first start.
func restore(path, root string, force bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	pass, err := termpass.Read("key backup passphrase: ", false)
	if err != nil {
		return err
	}
	files, err := vault.Restore(b, pass, root, force)
	if err != nil {
		return err
	}
	for _, f := range files {
		fmt.Printf("restored %s (%v)\n", filepath.Join(root, f.Path), f.Mode)
	}
	fmt.Println("each file has the owner of its directory; check it is dba-controller before starting the controller")
	return nil
}
