// Delete code sandboxes that have passed their individual idle windows.

package api

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

type codeIdleSweepStore interface {
	sweeperStore
	ListForIdleCodeDelete(cutoff, fallbackSeconds int64) ([]*store.SandboxRecord, error)
}

// RunCodeIdleSweeps checks code sandboxes independently of general idle cleanup.
func (w *IdleSweepWorkers) RunCodeIdleSweeps(ctx context.Context, sandboxStore codeIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, sweepLockDB *sql.DB) {
	if !cfg.ServesSandboxKind(runnerruntime.KindCode) {
		return
	}
	slog.Info("code idle sweeper enabled",
		"sweep_interval", cfg.CodeIdleSweepInterval.String(),
		"idle_delete_safety_buffer", cfg.CodeIdleDeleteSafetyBuffer.String(),
		"sweep_concurrency", sweepConcurrency(cfg))
	tlsCfg := runnerControlTLS(cfg)
	runIdleSweeps(ctx, cfg.CodeIdleSweepInterval, sweepLockDB, store.CodeIdleSweepLock, func() error {
		w.sweepIdleCodeSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, mrec, time.Now())
		return ctx.Err()
	})
}

func codeIdleWindow(cfg *config.APIConfig, timeoutMs int64) time.Duration {
	if timeoutMs > 0 {
		return time.Duration(timeoutMs) * time.Millisecond
	}
	return ephemeralIdleWindow(cfg)
}

// A same-name create must also allow a final activity write from another pod.
func codeDeleteCutoff(cfg *config.APIConfig, now time.Time) int64 {
	return now.Unix() - deleteActivityLag(cfg) - idleSeconds(cfg.CodeIdleDeleteSafetyBuffer)
}

func (w *IdleSweepWorkers) sweepIdleCodeSandboxes(ctx context.Context, sandboxStore codeIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, mrec *metrics.APIRecorder, now time.Time) sweepStats {
	cutoff := codeDeleteCutoff(cfg, now)
	records, err := sandboxStore.ListForIdleCodeDelete(cutoff, idleSeconds(ephemeralIdleWindow(cfg)))
	if err != nil {
		slog.Error("idle sweep list code candidates failed", "err", err)
		return sweepStats{}
	}
	return w.sweepConcurrently(ctx, sandboxStore, "code", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		window := codeIdleWindow(cfg, rec.IdleTimeoutMs)
		if rec.Kind != store.KindCode || rec.Status != "running" || window <= 0 || rec.LastActiveAt > cutoff-idleSeconds(window) {
			return false, nil
		}
		deleted, err := deleteIdleSandbox(ctx, sandboxStore, reg, cfg, tlsCfg, rec, now, "code")
		if deleted {
			observeDrainEndedByOtherDelete(mrec, rec)
		}
		return deleted, err
	})
}
