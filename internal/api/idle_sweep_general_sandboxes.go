// Stop idle general sandboxes. Delete stopped and ephemeral sandboxes.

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
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

type generalIdleSweepStore interface {
	sweeperStore
	ListForIdleReapDelete(cutoff int64) ([]*store.SandboxRecord, error)
	ListForIdleReapStop(cutoff int64, ephemeral bool) ([]*store.SandboxRecord, error)
	UpdateStatus(id, status string) error
}

// RunGeneralIdleSweeps stops or deletes idle general sandboxes until ctx ends.
func (w *IdleSweepWorkers) RunGeneralIdleSweeps(ctx context.Context, sandboxStore generalIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, sweepLockDB *sql.DB) {
	if ephemeralIdleWindow(cfg) <= 0 {
		slog.Info("general idle sweeper disabled")
		return
	}
	slog.Info("general idle sweeper enabled",
		"idle_stop_after", formatIdleDur(cfg.IdleStopAfter),
		"idle_delete_after", formatIdleDur(cfg.IdleDeleteAfter),
		"idle_delete_safety_buffer", cfg.IdleDeleteSafetyBuffer.String(),
		"activity_lag", activityLag(cfg).String(),
		"max_response_activity", maxResponseActivity(cfg).String(),
		"orphan_reap_buffer", orphanReapBuffer(cfg).String(),
		"sweep_interval", cfg.IdleSweepInterval.String(),
		"sweep_concurrency", sweepConcurrency(cfg))
	tlsCfg := runnerControlTLS(cfg)
	runIdleSweeps(ctx, cfg.IdleSweepInterval, sweepLockDB, store.GeneralIdleSweepLock, func() error {
		return w.sweepIdleGeneralSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, time.Now())
	})
}

func formatIdleDur(duration time.Duration) string {
	if duration <= 0 {
		return "off"
	}
	return duration.String()
}

func (w *IdleSweepWorkers) sweepIdleGeneralSandboxes(ctx context.Context, sandboxStore generalIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cfg.IdleStopAfter > 0 {
		w.sweepIdleStopSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cfg.IdleDeleteAfter > 0 {
		w.sweepIdleDeleteSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ephemeralIdleWindow(cfg) > 0 {
		w.sweepEphemeralSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, now)
	}
	return nil
}

func (w *IdleSweepWorkers) sweepIdleStopSandboxes(ctx context.Context, sandboxStore generalIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) sweepStats {
	stopCutoff := now.Unix() - idleSeconds(cfg.IdleStopAfter) - idleSeconds(activityLag(cfg))

	records, err := sandboxStore.ListForIdleReapStop(stopCutoff, false)
	if err != nil {
		slog.Error("idle sweep list stop candidates failed", "err", err)
		return sweepStats{}
	}

	return w.sweepConcurrently(ctx, sandboxStore, "stop", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Status != "running" || rec.LastActiveAt > stopCutoff {
			return false, nil
		}
		if orphanReapDue(reg, rec.RunnerID, cfg, now) {
			return reapOrphanSandbox(sandboxStore, rec, rec.RunnerID), nil
		}
		controlAddr := resolveControlAddr(rec, reg)
		rpcCtx, cancel := context.WithTimeout(ctx, runnerLifecycleBudget)
		err := runnerctl.StopSandbox(rpcCtx, controlAddr, cfg.RunnerAPIKey, tlsCfg, rec.ID)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("idle stop failed", "sandbox_id", rec.ID, "err", err)
			}
			return false, &runnerCallError{err}
		}
		if err := sandboxStore.UpdateStatus(rec.ID, "stopped"); err != nil {
			slog.Error("idle stop status update failed", "sandbox_id", rec.ID, "err", err)
			return false, err
		}
		logSandboxStopped(rec.ID, rec.RunnerID, "idle")
		return true, nil
	})
}

func (w *IdleSweepWorkers) sweepIdleDeleteSandboxes(ctx context.Context, sandboxStore generalIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) sweepStats {
	deleteCutoff := now.Unix() - idleSeconds(cfg.IdleDeleteAfter) - deleteActivityLag(cfg) - idleSeconds(cfg.IdleDeleteSafetyBuffer)

	records, err := sandboxStore.ListForIdleReapDelete(deleteCutoff)
	if err != nil {
		slog.Error("idle sweep list delete candidates failed", "err", err)
		return sweepStats{}
	}

	return w.sweepConcurrently(ctx, sandboxStore, "delete", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Status != "stopped" || rec.LastActiveAt > deleteCutoff {
			return false, nil
		}
		return deleteIdleSandbox(ctx, sandboxStore, reg, cfg, tlsCfg, rec, now, "idle")
	})
}

// Allow time for pending activity writes before deleting an ephemeral sandbox.
func (w *IdleSweepWorkers) sweepEphemeralSandboxes(ctx context.Context, sandboxStore generalIdleSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) sweepStats {
	cutoff := now.Unix() - idleSeconds(ephemeralIdleWindow(cfg)) - deleteActivityLag(cfg) - idleSeconds(cfg.IdleDeleteSafetyBuffer)

	records, err := sandboxStore.ListForIdleReapStop(cutoff, true)
	if err != nil {
		slog.Error("idle sweep list ephemeral candidates failed", "err", err)
		return sweepStats{}
	}

	return w.sweepConcurrently(ctx, sandboxStore, "ephemeral", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Kind == sandboxkind.Code || !rec.Ephemeral || rec.Status != "running" || rec.LastActiveAt > cutoff {
			return false, nil
		}
		return deleteIdleSandbox(ctx, sandboxStore, reg, cfg, tlsCfg, rec, now, "ephemeral")
	})
}

func logSandboxStopped(sandboxID, runnerID, reason string) {
	args := []any{"sandbox_id", sandboxID, "reason", reason}
	if runnerID != "" {
		args = append(args, "runner_id", runnerID)
	}
	slog.Info("sandbox stopped", args...)
}
