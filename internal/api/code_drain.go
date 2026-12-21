// This file gives the tasks of the code sandboxes that become draining their
// grace period, and then deletes each sandbox.

package api

import (
	"context"
	"log/slog"
	"math"
	"time"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// codeDrainRetryPause is the time between a try that failed and the next try
// for the same sandbox. A var so tests can shrink it.
var codeDrainRetryPause = 30 * time.Second

// CodeDrainer deletes draining code sandboxes in the background, when their
// tasks have ended or at their drain deadline. It runs one job for each
// sandbox that Drain gets. A job starts no try after the drain deadline of
// its sandbox, so the jobs are at most the code sandboxes whose drain
// deadline is not passed, plus the tries in progress. A job holds one call to
// the runner, and one sandbox lock connection only while it deletes. The
// drain timeout sweep deletes the sandboxes that the jobs leave.
type CodeDrainer struct {
	// ctx ends all jobs. A job that sees its end starts no runner call and no
	// delete.
	ctx      context.Context
	store    codeSandboxStore
	registry registry.RunnerRegistry
	config   *config.APIConfig
	metrics  *metrics.APIRecorder
	// deleteSlots bounds the deletes that run at the same time.
	deleteSlots *semaphore.Weighted
}

// NewCodeDrainer returns a drainer whose jobs end when ctx ends.
func NewCodeDrainer(ctx context.Context, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder) *CodeDrainer {
	return &CodeDrainer{
		ctx:         ctx,
		store:       sandboxStore,
		registry:    reg,
		config:      cfg,
		metrics:     mrec,
		deleteSlots: semaphore.NewWeighted(config.CodeDrainDeleteConcurrency),
	}
}

// CountDrainingCodeSandboxes returns a function that returns the number of
// code sandboxes that are draining in sandboxStore. After a store error, the
// function logs a warning and returns 0.
func CountDrainingCodeSandboxes(sandboxStore store.SandboxStore) func() float64 {
	return func() float64 {
		count, err := sandboxStore.Count(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, Draining: true})
		if err != nil {
			slog.Warn("metrics: count draining code sandboxes", "error", err)
			return 0
		}
		return float64(count)
	}
}

// Drain starts the job of each record and returns at once. The caller gives
// each sandbox one time, when it makes the sandbox draining.
func (d *CodeDrainer) Drain(records []*store.SandboxRecord) {
	for _, rec := range records {
		go d.drainThenDelete(rec)
	}
}

// drainThenDelete is the job of one sandbox. It asks the runner to remove the
// sandbox when its tasks have ended, or at the drain deadline of rec, and
// then deletes the sandbox. After a failure, it tries again after
// codeDrainRetryPause. It starts no try after the drain deadline, and ends
// there. The deadline ends no try in progress: the runner removes the sandbox
// at the deadline, and the delete comes after.
func (d *CodeDrainer) drainThenDelete(rec *store.SandboxRecord) {
	deadline := time.Unix(rec.DrainDeadline, 0)
	removedOnRunner, drained := false, false
	for d.ctx.Err() == nil && time.Now().Before(deadline) {
		if !removedOnRunner {
			drained, removedOnRunner = d.removeAfterGracePeriod(rec, time.Until(deadline))
		}
		if removedOnRunner && d.deleteRemoved(rec, drained) {
			return
		}
		pause(d.ctx, min(codeDrainRetryPause, time.Until(deadline)))
	}
}

// removeAfterGracePeriod asks the runner of rec to remove the sandbox when
// its tasks have ended, or after gracePeriod. It does not hold the sandbox
// lock. The call gets gracePeriod and runnerLifecycleBudget. It returns
// whether the runner stopped no task, and false for ok when the call failed.
func (d *CodeDrainer) removeAfterGracePeriod(rec *store.SandboxRecord, gracePeriod time.Duration) (drained, ok bool) {
	ctx, cancel := context.WithTimeout(d.ctx, gracePeriod+runnerLifecycleBudget)
	defer cancel()
	drained, err := runnerctl.DeleteSandboxAfterGracePeriod(ctx, resolveControlAddr(rec, d.registry), d.config.RunnerAPIKey, runnerControlTLS(d.config), rec.ID, wholeSeconds(gracePeriod))
	if err != nil {
		if d.ctx.Err() == nil {
			// The code only: the text of the error can hold the runner address.
			slog.Debug("code sandbox drain failed", "sandbox_id", rec.ID, "code", status.Code(err).String())
		}
		return false, false
	}
	return drained, true
}

// wholeSeconds returns duration in seconds, rounded up, so that the runner
// never waits less than duration. A duration below 0 gives 0.
func wholeSeconds(duration time.Duration) uint32 {
	return uint32(min(max(idleSeconds(duration), 0), math.MaxUint32))
}

// deleteRemoved deletes the sandbox that the runner removed, if its record is
// still draining. It calls the runner again, under the sandbox lock: only
// that call tells that no other delete is in progress. The wait for a delete
// slot, the wait for the lock and the delete get runnerLifecycleBudget
// together. It returns false if the delete failed or did not start. drained
// tells whether the runner stopped no task, for the log and the metric.
func (d *CodeDrainer) deleteRemoved(rec *store.SandboxRecord, drained bool) bool {
	ctx, cancel := context.WithTimeout(d.ctx, runnerLifecycleBudget)
	defer cancel()
	if d.deleteSlots.Acquire(ctx, 1) != nil {
		return false
	}
	defer d.deleteSlots.Release(1)
	deleted, err := deleteCodeSandbox(ctx, d.store, d.registry, d.config, rec.ID, (*store.SandboxRecord).IsDraining)
	if err != nil && d.ctx.Err() == nil {
		slog.Error("delete drained code sandbox failed", "sandbox_id", rec.ID, "runner_id", rec.RunnerID, "error", err)
	}
	if deleted != nil {
		logSandboxDeleted(rec.ID, rec.RunnerID, drainEndReason(drained))
		d.metrics.ObserveCodeDrainEnded(drainOutcome(drained).metricResult())
	}
	return err == nil
}

// drainEndReason returns the log reason of a delete that ends a drain.
func drainEndReason(drained bool) string {
	if drained {
		return "drained"
	}
	return "drain_timeout"
}

// drainOutcome is true when the runner stopped no task.
type drainOutcome bool

func (d drainOutcome) metricResult() string {
	if d {
		return metrics.CodeDrainResultDrained
	}
	return metrics.CodeDrainResultTimeout
}

// pause waits for duration or until ctx ends.
func pause(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
