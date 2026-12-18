// Share scheduling, idle windows and deletion between general and code idle sweeps.

package api

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// Allow a round trip beyond the runner's transition deadline. Tests can shorten it.
var runnerLifecycleBudget = runnerruntime.TransitionBudget + time.Minute

type sweeperStore interface {
	GetAnyKind(id string) (*store.SandboxRecord, error)
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// Each idle sweeper has its own ticker and Postgres leader lock.
func runIdleSweeps(ctx context.Context, interval time.Duration, sweepLockDB *sql.DB, key store.SweepLockKey, sweep func() error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if sweepLockDB == nil {
			_ = sweep()
			continue
		}
		ran, err := store.TryRun(ctx, sweepLockDB, key, sweep)
		if err != nil {
			slog.Error("idle sweep failed", "lock", key, "err", err)
		} else if !ran {
			slog.Debug("idle sweep skipped: another pod holds the lock", "lock", key)
		}
	}
}

// Code sandboxes without an explicit timeout use the general ephemeral window.
func ephemeralIdleWindow(cfg *config.APIConfig) time.Duration {
	if cfg.IdleStopAfter > 0 {
		return cfg.IdleStopAfter
	}
	return cfg.IdleDeleteAfter
}

// Round up so a sub-second safety buffer does not disappear.
func idleSeconds(duration time.Duration) int64 {
	secs := int64(duration / time.Second)
	if duration%time.Second != 0 {
		secs++ // ceil without duration+time.Second overflowing near math.MaxInt64
	}
	return secs
}

// Requests are blocked after one lag. Allow another for the last activity write.
func deleteActivityLag(cfg *config.APIConfig) int64 {
	return 2 * idleSeconds(activityLag(cfg))
}

// deleteIdleSandbox deletes rec on the runner, then in the store. Callers hold
// the sandbox lock. Any failure leaves the row in place so the next sweep retries.
func deleteIdleSandbox(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, rec *store.SandboxRecord, now time.Time, reason string) (bool, error) {
	if orphanReapDue(reg, rec.RunnerID, cfg, now) {
		return reapOrphanSandbox(sandboxStore, rec, rec.RunnerID), nil
	}
	controlAddr := resolveControlAddr(rec, reg)
	rpcCtx, cancel := context.WithTimeout(ctx, runnerLifecycleBudget)
	err := runnerctl.DeleteSandbox(rpcCtx, controlAddr, cfg.RunnerAPIKey, tlsCfg, rec.ID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("idle delete failed", "sandbox_id", rec.ID, "reason", reason, "err", err)
		}
		return false, &runnerCallError{err}
	}
	if err := sandboxStore.Delete(rec.ID); err != nil {
		slog.Error("idle delete store failed", "sandbox_id", rec.ID, "reason", reason, "err", err)
		return false, err
	}
	logSandboxDeleted(rec.ID, rec.RunnerID, reason)
	return true, nil
}

func resolveControlAddr(rec *store.SandboxRecord, reg registry.RunnerRegistry) string {
	if rec == nil {
		return ""
	}
	if rec.RunnerID != "" {
		if run, ok := reg.Get(rec.RunnerID); ok {
			if addr := strings.TrimSpace(run.ControlGRPCAddr); addr != "" {
				return addr
			}
		}
	}
	return rec.RunnerControlGRPCAddr
}

func orphanReapBuffer(cfg *config.APIConfig) time.Duration {
	if cfg == nil || cfg.OrphanReapBuffer <= 0 {
		return 5 * time.Minute
	}
	return cfg.OrphanReapBuffer
}

func orphanReapDue(reg registry.RunnerRegistry, runnerID string, cfg *config.APIConfig, now time.Time) bool {
	if runnerID == "" {
		return false
	}
	return reg.GoneLongEnough(runnerID, orphanReapBuffer(cfg), now)
}

// reapOrphanSandbox reports whether it deleted the record of rec.
func reapOrphanSandbox(sandboxStore sweeperStore, rec *store.SandboxRecord, runnerID string) bool {
	if err := sandboxStore.Delete(rec.ID); err != nil {
		slog.Error("idle orphan reap store failed", "sandbox_id", rec.ID, "runner_id", runnerID, "err", err)
		return false
	}
	logSandboxDeleted(rec.ID, runnerID, "orphan")
	return true
}

func logSandboxDeleted(sandboxID, runnerID, reason string) {
	args := []any{"sandbox_id", sandboxID, "reason", reason}
	if runnerID != "" {
		args = append(args, "runner_id", runnerID)
	}
	slog.Info("sandbox deleted", args...)
}
