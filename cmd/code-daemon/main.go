// Entrypoint for the code daemon.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/n8n-io/sandbox-service/internal/codedaemon"
	"github.com/n8n-io/sandbox-service/internal/daemon/guestinit"
	"github.com/n8n-io/sandbox-service/internal/envvar"
	"github.com/n8n-io/sandbox-service/internal/logging"
)

// main runs the daemon until it exits or receives SIGTERM or SIGINT.
func main() {
	level := slog.LevelInfo
	if levelName := envvar.Get("CODE_DAEMON_LOG_LEVEL"); levelName != "" {
		var err error
		level, err = logging.ParseLevel(levelName)
		if err != nil {
			slog.Error("invalid code daemon log level", "error", err)
			os.Exit(1)
		}
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
	cfg, err := codedaemon.LoadConfig()
	if err != nil {
		slog.Error("load code daemon config", "error", err)
		os.Exit(1)
	}
	// In a Firecracker guest the daemon starts without the runtime volume, so
	// the registry is read after the runner mounts it.
	if guestinit.RunsAsGuestDaemon() {
		codedaemon.RunInGuest(cfg)
	}
	if err := cfg.LoadRuntime(); err != nil {
		slog.Error("load code runtime", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := codedaemon.New(cfg).Run(ctx); err != nil {
		slog.Error("code daemon exited", "error", err)
		os.Exit(1)
	}
}
