// Run the idle sweeper. Stop idle running sandboxes that are not ephemeral and
// delete idle stopped or ephemeral ones. When the runner of a sandbox has been
// gone for a long time, drop its record instead.

package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// runnerLifecycleBudget bounds each sweeper RPC: the runner's own budget plus a
// round-trip margin. An abandoned call is retried next sweep; the runner
// finishes it regardless, and stop/delete are idempotent. Var so tests can shrink it.
var runnerLifecycleBudget = runnerruntime.TransitionBudget + time.Minute

func idleSweepEnabled(cfg *config.APIConfig) bool {
	return cfg.IdleStopAfter > 0 || cfg.IdleDeleteAfter > 0 || cfg.ServesSandboxKind(runnerruntime.KindCode)
}

// LogIdleSweepConfig logs whether the idle sweeper runs and with which settings.
func LogIdleSweepConfig(cfg *config.APIConfig) {
	if !idleSweepEnabled(cfg) {
		slog.Info("idle sandbox sweeper disabled")
		return
	}
	slog.Info("idle sandbox sweeper enabled",
		"idle_stop_after", formatIdleDur(cfg.IdleStopAfter),
		"idle_delete_after", formatIdleDur(cfg.IdleDeleteAfter),
		"idle_delete_safety_buffer", cfg.IdleDeleteSafetyBuffer.String(),
		"activity_lag", activityLag(cfg).String(),
		"max_response_activity", maxResponseActivity(cfg).String(),
		"orphan_reap_buffer", orphanReapBuffer(cfg).String(),
		"sweep_interval", cfg.IdleSweepInterval.String(),
		"code_sweep_interval", cfg.CodeIdleSweepInterval.String(),
		"code_delete_buffer", cfg.CodeIdleDeleteSafetyBuffer.String(),
		"sweep_concurrency", sweepConcurrency(cfg))
}

func sweepConcurrency(cfg *config.APIConfig) int {
	if cfg == nil || cfg.IdleSweepConcurrency <= 0 {
		return 1
	}
	return cfg.IdleSweepConcurrency
}

func formatIdleDur(duration time.Duration) string {
	if duration <= 0 {
		return "off"
	}
	return duration.String()
}

func orphanReapBuffer(cfg *config.APIConfig) time.Duration {
	if cfg == nil || cfg.OrphanReapBuffer <= 0 {
		return 5 * time.Minute
	}
	return cfg.OrphanReapBuffer
}

func logSandboxStopped(sandboxID, runnerID, reason string) {
	args := []any{"sandbox_id", sandboxID, "reason", reason}
	if runnerID != "" {
		args = append(args, "runner_id", runnerID)
	}
	slog.Info("sandbox stopped", args...)
}

func logSandboxDeleted(sandboxID, runnerID, reason string) {
	args := []any{"sandbox_id", sandboxID, "reason", reason}
	if runnerID != "" {
		args = append(args, "runner_id", runnerID)
	}
	slog.Info("sandbox deleted", args...)
}

// sweeperStore is the store of the idle sweeper.
type sweeperStore interface {
	ListForIdleReapDelete(cutoff int64) ([]*store.SandboxRecord, error)
	ListForIdleCodeDelete(cutoff, fallbackSeconds int64) ([]*store.SandboxRecord, error)
	ListForIdleReapStop(cutoff int64, ephemeral bool) ([]*store.SandboxRecord, error)
	GetAnyKind(id string) (*store.SandboxRecord, error)
	UpdateStatus(id, status string) error
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// StartIdleSweeper runs periodic stop/delete for idle sandboxes until ctx is done.
// When sweepLockDB is non-nil (Postgres multi-pod), only the advisory-lock holder runs each sweep.
func StartIdleSweeper(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, sweepLockDB *sql.DB) {
	if !idleSweepEnabled(cfg) {
		return
	}
	tlsCfg := runnerControlTLS(cfg)
	sweepCode := func() error {
		sweepIdleCodeSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, mrec, time.Now())
		return ctx.Err()
	}
	sweepGeneral := func() error {
		return sweepIdleGeneralSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, time.Now())
	}

	// One loop keeps the passes from competing for the same sweep lock.
	go func() {
		general := time.NewTicker(cfg.IdleSweepInterval)
		defer general.Stop()
		// Code sandboxes can outlive the route that created them.
		code := time.NewTicker(cfg.CodeIdleSweepInterval)
		defer code.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-code.C:
				runIdleSweep(ctx, sweepLockDB, sweepCode)
			case <-general.C:
				runIdleSweep(ctx, sweepLockDB, sweepGeneral)
			}
		}
	}()
}

func runIdleSweep(ctx context.Context, sweepLockDB *sql.DB, sweep func() error) {
	if sweepLockDB == nil {
		_ = sweep()
		return
	}
	ran, err := store.TryRun(ctx, sweepLockDB, sweep)
	if err != nil {
		slog.Error("idle sweep failed", "err", err)
	} else if !ran {
		slog.Debug("idle sweep skipped: another pod holds the lock")
	}
}

func sweepIdleGeneralSandboxes(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cfg.IdleStopAfter > 0 {
		sweepIdleStopSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cfg.IdleDeleteAfter > 0 {
		sweepIdleDeleteSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ephemeralIdleWindow(cfg) > 0 {
		sweepEphemeralSandboxes(ctx, sandboxStore, reg, cfg, tlsCfg, now)
	}
	return nil
}

// ephemeralIdleWindow is how long an ephemeral sandbox may idle before deletion:
// the idle-stop window, or the idle-delete window when idle stop is disabled.
// Both the request-path fence and sweepEphemeralSandboxes use it.
func ephemeralIdleWindow(cfg *config.APIConfig) time.Duration {
	if cfg.IdleStopAfter > 0 {
		return cfg.IdleStopAfter
	}
	return cfg.IdleDeleteAfter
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

func withLockedSandbox(ctx context.Context, sandboxStore sweeperStore, id string, fn func(*store.SandboxRecord)) error {
	unlock, err := sandboxStore.LockSandbox(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	rec, err := sandboxStore.GetAnyKind(id)
	if err != nil {
		return err
	}
	if rec != nil {
		fn(rec)
	}
	return nil
}

// sweepAction runs under the sandbox lock with the record re-read. err is a
// runner RPC failure (*runnerCallError) or a store failure.
type sweepAction func(ctx context.Context, rec *store.SandboxRecord) (acted bool, err error)

type sweepStats struct {
	candidates, acted, skippedUnreachable, failed int
}

func runnerKey(rec *store.SandboxRecord) string {
	if rec.RunnerID != "" {
		return rec.RunnerID
	}
	return rec.RunnerControlGRPCAddr
}

func groupByRunner(records []*store.SandboxRecord) map[string][]*store.SandboxRecord {
	groups := make(map[string][]*store.SandboxRecord)
	for _, rec := range records {
		if rec != nil {
			key := runnerKey(rec)
			groups[key] = append(groups[key], rec)
		}
	}
	return groups
}

// runnerCallError marks a runner RPC failure so the sweep can tell it from a
// store failure.
type runnerCallError struct{ err error }

func (e *runnerCallError) Error() string { return e.err.Error() }
func (e *runnerCallError) Unwrap() error { return e.err }

// runnerUnreachable reports whether a runner call could not reach the runner.
// grpc-go returns Unavailable for connect failures, including hosts that
// silently drop packets: its 20s MinConnectTimeout is far below
// runnerLifecycleBudget, so DeadlineExceeded means the call connected and hung.
func runnerUnreachable(err error) bool {
	var rpcErr *runnerCallError
	return errors.As(err, &rpcErr) && status.Code(rpcErr.err) == codes.Unavailable
}

// workPool runs tasks with bounded concurrency. Go blocks while full, so
// callers queue FIFO.
type workPool struct{ group *errgroup.Group }

func newWorkPool(limit int) *workPool {
	group := new(errgroup.Group)
	group.SetLimit(limit)
	return &workPool{group: group}
}

func (w *workPool) Go(fn func()) { w.group.Go(func() error { fn(); return nil }) }

func (w *workPool) Wait() { _ = w.group.Wait() }

// sweepPool runs a phase's candidates with bounded concurrency and skips a
// runner's remaining candidates once one call proves it unreachable.
type sweepPool struct {
	ctx   context.Context
	store sweeperStore
	phase string
	act   sweepAction
	pool  *workPool

	mu          sync.Mutex
	unreachable map[string]struct{}
	stats       sweepStats
}

func newSweepPool(ctx context.Context, sandboxStore sweeperStore, phase string, limit, candidates int, act sweepAction) *sweepPool {
	return &sweepPool{
		ctx:         ctx,
		store:       sandboxStore,
		phase:       phase,
		act:         act,
		pool:        newWorkPool(limit),
		unreachable: make(map[string]struct{}),
		stats:       sweepStats{candidates: candidates},
	}
}

// run executes one candidate under its sandbox lock and records the outcome.
func (p *sweepPool) run(rec *store.SandboxRecord) {
	var acted bool
	var actErr error
	lockErr := withLockedSandbox(p.ctx, p.store, rec.ID, func(fresh *store.SandboxRecord) {
		acted, actErr = p.act(p.ctx, fresh)
	})

	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case lockErr != nil:
		if p.ctx.Err() == nil {
			slog.Error("idle sweep lock or refresh failed", "phase", p.phase, "sandbox_id", rec.ID, "err", lockErr)
		}
		p.stats.failed++
	case actErr != nil:
		if runnerUnreachable(actErr) {
			p.unreachable[runnerKey(rec)] = struct{}{}
		}
		p.stats.failed++
	case acted:
		p.stats.acted++
	}
}

// submit runs every runner's candidates and returns once all submitters are
// scheduled.
func (p *sweepPool) submit(groups map[string][]*store.SandboxRecord) {
	var submitters sync.WaitGroup
	for key, group := range groups {
		submitters.Add(1)
		go func(key string, group []*store.SandboxRecord) {
			defer submitters.Done()
			p.submitRunner(key, group)
		}(key, group)
	}
	submitters.Wait()
}

// submitRunner probes the runner with the first candidate and submits the rest
// only if the probe reached it, so a dead runner costs one call per sweep.
func (p *sweepPool) submitRunner(key string, group []*store.SandboxRecord) {
	probed := make(chan struct{})
	p.pool.Go(func() {
		p.run(group[0])
		close(probed)
	})
	<-probed

	rest := group[1:]
	for index, rec := range rest {
		if p.ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		_, down := p.unreachable[key]
		if down {
			p.stats.skippedUnreachable += len(rest) - index
		}
		p.mu.Unlock()
		if down {
			return
		}
		p.pool.Go(func() { p.run(rec) })
	}
}

// wait blocks until every submitted call is done and returns the stats.
func (p *sweepPool) wait() sweepStats {
	p.pool.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// unreachableCount returns the number of runners marked unreachable.
func (p *sweepPool) unreachableCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.unreachable)
}

// sweepConcurrently runs act over records with a bounded, runner-aware pool.
func sweepConcurrently(ctx context.Context, sandboxStore sweeperStore, cfg *config.APIConfig, phase string, records []*store.SandboxRecord, act sweepAction) sweepStats {
	start := time.Now()
	pool := newSweepPool(ctx, sandboxStore, phase, sweepConcurrency(cfg), len(records), act)
	pool.submit(groupByRunner(records))
	stats := pool.wait()

	if stats.candidates > 0 {
		slog.Info("idle sweep phase done",
			"phase", phase,
			"candidates", stats.candidates,
			"acted", stats.acted,
			"skipped_unreachable", stats.skippedUnreachable,
			"failed", stats.failed,
			"unreachable_runners", pool.unreachableCount(),
			"elapsed", time.Since(start).String())
	}
	return stats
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

// idleSeconds converts an idle window or buffer to whole seconds, rounding up so
// that nothing acts before the configured duration has fully elapsed and a
// sub-second safety buffer does not truncate to none.
func idleSeconds(duration time.Duration) int64 {
	secs := int64(duration / time.Second)
	if duration%time.Second != 0 {
		secs++ // ceil without duration+time.Second overflowing near math.MaxInt64
	}
	return secs
}

// deleteActivityLag is what the delete sweeps add to their window: the request
// path fences a sandbox one activity lag after the window, and a request let
// through just before the fence can take another lag to be written.
func deleteActivityLag(cfg *config.APIConfig) int64 {
	return 2 * idleSeconds(activityLag(cfg))
}

func sweepIdleDeleteSandboxes(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) sweepStats {
	deleteCutoff := now.Unix() - idleSeconds(cfg.IdleDeleteAfter) - deleteActivityLag(cfg) - idleSeconds(cfg.IdleDeleteSafetyBuffer)

	records, err := sandboxStore.ListForIdleReapDelete(deleteCutoff)
	if err != nil {
		slog.Error("idle sweep list delete candidates failed", "err", err)
		return sweepStats{}
	}

	return sweepConcurrently(ctx, sandboxStore, cfg, "delete", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Status != "stopped" || rec.LastActiveAt > deleteCutoff {
			return false, nil
		}
		return deleteIdleSandbox(ctx, sandboxStore, reg, cfg, tlsCfg, rec, now, "idle")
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

func sweepIdleCodeSandboxes(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, mrec *metrics.APIRecorder, now time.Time) sweepStats {
	cutoff := codeDeleteCutoff(cfg, now)
	records, err := sandboxStore.ListForIdleCodeDelete(cutoff, idleSeconds(ephemeralIdleWindow(cfg)))
	if err != nil {
		slog.Error("idle sweep list code candidates failed", "err", err)
		return sweepStats{}
	}
	return sweepConcurrently(ctx, sandboxStore, cfg, "code", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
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

// sweepEphemeralSandboxes deletes running general ephemeral sandboxes idle past their
// window, twice the activity lag and the safety buffer. The request path
// already refuses them past the window and one lag, so the fence is up before
// the irreversible delete.
func sweepEphemeralSandboxes(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) sweepStats {
	cutoff := now.Unix() - idleSeconds(ephemeralIdleWindow(cfg)) - deleteActivityLag(cfg) - idleSeconds(cfg.IdleDeleteSafetyBuffer)

	records, err := sandboxStore.ListForIdleReapStop(cutoff, true)
	if err != nil {
		slog.Error("idle sweep list ephemeral candidates failed", "err", err)
		return sweepStats{}
	}

	return sweepConcurrently(ctx, sandboxStore, cfg, "ephemeral", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Kind == store.KindCode || !rec.Ephemeral || rec.Status != "running" || rec.LastActiveAt > cutoff {
			return false, nil
		}
		return deleteIdleSandbox(ctx, sandboxStore, reg, cfg, tlsCfg, rec, now, "ephemeral")
	})
}

func sweepIdleStopSandboxes(ctx context.Context, sandboxStore sweeperStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, now time.Time) sweepStats {
	stopCutoff := now.Unix() - idleSeconds(cfg.IdleStopAfter) - idleSeconds(activityLag(cfg))

	records, err := sandboxStore.ListForIdleReapStop(stopCutoff, false)
	if err != nil {
		slog.Error("idle sweep list stop candidates failed", "err", err)
		return sweepStats{}
	}

	return sweepConcurrently(ctx, sandboxStore, cfg, "stop", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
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
