// Package agent wires the dba-agent loops together: enrollment, heartbeat and job polling.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/buildinfo"
)

// Run enrolls if needed, then heartbeats and executes jobs until ctx is canceled.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if !client.Enrolled(cfg.StateDir) {
		log.Info("not enrolled; enrolling", "controller", cfg.ControllerURL, "host", cfg.Hostname, "env", cfg.Env)
		if err := client.Enroll(ctx, cfg); err != nil {
			return err
		}
		log.Info("enrolled; bootstrap_token is no longer needed and can be removed from agent.yaml")
	}
	c, err := client.Load(cfg)
	if err != nil {
		return err
	}
	log = log.With("agent", c.AgentID)

	runner, err := jobrunner.New(c, filepath.Join(cfg.StateDir, "state.db"), log)
	if err != nil {
		return err
	}
	defer runner.Close()
	runner.Register("noop", jobrunner.Noop{})
	runner.Recover(ctx)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); heartbeatLoop(ctx, c, runner, cfg.HeartbeatInterval, log) }()
	err = pollLoop(ctx, c, runner, cfg.PollWait, log)
	wg.Wait()
	return err
}

func heartbeatLoop(ctx context.Context, c *client.Client, r *jobrunner.Runner, every time.Duration, log *slog.Logger) {
	send := func() {
		resp, err := c.Heartbeat(ctx, api.HeartbeatRequest{
			AgentVersion: buildinfo.Version, OS: runtime.GOOS, Arch: runtime.GOARCH, RunningJobs: r.Running(),
		})
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("heartbeat failed", "err", err)
			}
			return
		}
		if skew := time.Since(resp.ServerTime); skew > time.Minute || skew < -time.Minute {
			log.Warn("clock skew with controller", "skew", skew.Round(time.Second).String())
		}
	}
	send()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			send()
		}
	}
}

// pollLoop runs one job at a time. Per-instance locking (DESIGN 5.2) comes with engine handlers.
func pollLoop(ctx context.Context, c *client.Client, r *jobrunner.Runner, wait time.Duration, log *slog.Logger) error {
	backoff := time.Second
	for ctx.Err() == nil {
		j, err := c.NextJob(ctx, wait)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if errors.Is(err, client.ErrUnauthorized) {
				return err // revoked or superseded certificate: a human must re-enroll
			}
			log.Warn("polling jobs failed", "err", err, "retry_in", backoff.String())
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		if j != nil {
			r.Execute(ctx, *j)
		}
	}
	return ctx.Err()
}
