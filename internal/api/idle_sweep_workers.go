// Run idle sweep operations under sandbox locks with a shared concurrency limit.

package api

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/store"
)

// IdleSweepWorkers shares one sandbox lock budget across both idle sweepers on this replica.
type IdleSweepWorkers struct {
	slots chan struct{}
}

func NewIdleSweepWorkers(cfg *config.APIConfig) *IdleSweepWorkers {
	return &IdleSweepWorkers{slots: make(chan struct{}, sweepConcurrency(cfg))}
}

func sweepConcurrency(cfg *config.APIConfig) int {
	if cfg == nil || cfg.IdleSweepConcurrency <= 0 {
		return 1
	}
	return cfg.IdleSweepConcurrency
}

// sweepAction runs under the sandbox lock with the record re-read. err is a
// runner RPC failure (*runnerCallError) or a store failure.
type sweepAction func(ctx context.Context, rec *store.SandboxRecord) (acted bool, err error)

type sweepStats struct {
	candidates, acted, skippedUnreachable, failed int
}

// sweepConcurrently runs act over records with a bounded, runner-aware pool.
func (w *IdleSweepWorkers) sweepConcurrently(ctx context.Context, sandboxStore sweeperStore, phase string, records []*store.SandboxRecord, act sweepAction) sweepStats {
	start := time.Now()
	pool := w.newSweepPool(ctx, sandboxStore, phase, len(records), act)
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

// sweepPool tracks one phase. Only the worker slots are shared across phases.
type sweepPool struct {
	ctx     context.Context
	store   sweeperStore
	phase   string
	act     sweepAction
	workers *IdleSweepWorkers
	pending sync.WaitGroup

	mu          sync.Mutex
	unreachable map[string]struct{}
	stats       sweepStats
}

func (w *IdleSweepWorkers) newSweepPool(ctx context.Context, sandboxStore sweeperStore, phase string, candidates int, act sweepAction) *sweepPool {
	return &sweepPool{
		ctx:         ctx,
		store:       sandboxStore,
		phase:       phase,
		act:         act,
		workers:     w,
		unreachable: make(map[string]struct{}),
		stats:       sweepStats{candidates: candidates},
	}
}

func runnerKey(rec *store.SandboxRecord) string {
	if rec.RunnerID != "" {
		return rec.RunnerID
	}
	return rec.RunnerControlGRPCAddr
}

func groupByRunner(records []*store.SandboxRecord) map[string][]*store.SandboxRecord {
	groupsByRunner := make(map[string][]*store.SandboxRecord)
	for _, rec := range records {
		if rec != nil {
			key := runnerKey(rec)
			groupsByRunner[key] = append(groupsByRunner[key], rec)
		}
	}
	return groupsByRunner
}

// submit runs every runner's candidates and returns once all submitters are
// scheduled.
func (p *sweepPool) submit(groupsByRunner map[string][]*store.SandboxRecord) {
	var submitters sync.WaitGroup
	for key, group := range groupsByRunner {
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
	if !p.schedule(func() {
		p.run(group[0])
		close(probed)
	}) {
		return
	}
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
		if !p.schedule(func() { p.run(rec) }) {
			return
		}
	}
}

// Each phase waits only for its own operations, even when the other sweep is busy.
func (p *sweepPool) schedule(operation func()) bool {
	select {
	case <-p.ctx.Done():
		return false
	case p.workers.slots <- struct{}{}:
	}
	p.pending.Go(func() {
		defer func() { <-p.workers.slots }()
		operation()
	})
	return true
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

// wait blocks until every submitted call is done and returns the stats.
func (p *sweepPool) wait() sweepStats {
	p.pending.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

func (p *sweepPool) unreachableCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.unreachable)
}

// runnerCallError marks a runner RPC failure so the sweep can tell it from a
// store failure.
type runnerCallError struct{ err error }

func (e *runnerCallError) Error() string { return e.err.Error() }
func (e *runnerCallError) Unwrap() error { return e.err }

// grpc-go returns Unavailable for connect failures. DeadlineExceeded can mean
// the call connected and hung, so it must not skip the rest of the runner.
func runnerUnreachable(err error) bool {
	var rpcErr *runnerCallError
	return errors.As(err, &rpcErr) && status.Code(rpcErr.err) == codes.Unavailable
}
