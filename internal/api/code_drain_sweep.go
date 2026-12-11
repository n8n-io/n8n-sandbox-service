// This file deletes the code sandboxes that stay draining longer than the
// drain timeout.

package api

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// codeDrainTimeout is how long a code sandbox can stay draining before the
// API deletes it. A drain with the longest task timeout and the default
// output expiry ends after about 24 minutes: 2 minutes of upload, 15 minutes
// of task, 5 seconds of cancel grace, 5 minutes until the outputs expire and
// 2 minutes for one download.
const codeDrainTimeout = 30 * time.Minute

// codeDrainSweepInterval is the time between two drain timeout sweeps of a
// pod. A var so tests can shrink it.
var codeDrainSweepInterval = time.Minute

// codeDrainSweepStore is the store of the drain timeout sweep.
type codeDrainSweepStore interface {
	sweeperStore
	ListCodeSandboxesDrainingSince(cutoff int64) ([]*store.SandboxRecord, error)
}

// RunCodeDrainSweeps deletes the code sandboxes that are draining for
// codeDrainTimeout or longer, every codeDrainSweepInterval until ctx ends. The
// first sweep starts at a random time, so that the API pods do not all sweep
// at once. A pod sweeps without a leader lock, because each delete runs under
// the sandbox lock on the record read again.
func RunCodeDrainSweeps(ctx context.Context, sandboxStore codeDrainSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder) {
	tlsCfg := runnerControlTLS(cfg)
	timer := time.NewTimer(rand.N(codeDrainSweepInterval)) //nolint:gosec // jitter that spreads the sweeps of the pods, not a secret
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		sweepCodeDrainTimeouts(ctx, sandboxStore, reg, cfg, tlsCfg, mrec, time.Now())
		timer.Reset(codeDrainSweepInterval)
	}
}

// sweepCodeDrainTimeouts deletes the code sandboxes that, at now, are
// draining for codeDrainTimeout or longer. It deletes one sandbox at a time,
// so it holds one sandbox lock connection and leaves the others to the
// requests and to the idle sweep. After a runner does not answer a delete, it
// leaves the other sandboxes of that runner to the next sweep, so it sends
// one call to a runner that hangs.
func sweepCodeDrainTimeouts(ctx context.Context, sandboxStore codeDrainSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, mrec *metrics.APIRecorder, now time.Time) {
	cutoff := now.Add(-codeDrainTimeout).Unix()

	records, err := sandboxStore.ListCodeSandboxesDrainingSince(cutoff)
	if err != nil {
		slog.Error("drain timeout sweep list candidates failed", "err", err)
		return
	}

	for _, recordsOfRunner := range groupByRunner(records) {
		for _, rec := range recordsOfRunner {
			if ctx.Err() != nil || !deleteIfDrainTimedOut(ctx, sandboxStore, reg, cfg, tlsCfg, mrec, rec.ID, cutoff, now) {
				break
			}
		}
	}
}

// deleteIfDrainTimedOut locks the sandbox id and reads its record again. It
// deletes the sandbox if the record started draining at cutoff or before. It
// returns false if the lock or the read failed, or if the runner did not
// answer the delete. The next sandbox of that runner would then fail too.
func deleteIfDrainTimedOut(ctx context.Context, sandboxStore codeDrainSweepStore, reg registry.RunnerRegistry, cfg *config.APIConfig, tlsCfg *runnerctl.TLS, mrec *metrics.APIRecorder, id string, cutoff int64, now time.Time) bool {
	var deleteErr error
	lockErr := withLockedSandbox(ctx, sandboxStore, id, func(rec *store.SandboxRecord) {
		if drainTimedOut(rec, cutoff) {
			var deleted bool
			deleted, deleteErr = deleteIdleSandbox(ctx, sandboxStore, reg, cfg, tlsCfg, rec, now, "drain_timeout")
			if deleted {
				mrec.ObserveCodeDrainEnded(metrics.CodeDrainResultTimeout)
			}
		}
	})
	if lockErr != nil && ctx.Err() == nil {
		slog.Error("drain timeout sweep lock or refresh failed", "sandbox_id", id, "err", lockErr)
	}
	return lockErr == nil && !runnerDidNotAnswer(deleteErr)
}

// runnerDidNotAnswer reports whether err is a runner call that did not reach
// the runner or ran out of time.
func runnerDidNotAnswer(err error) bool {
	var callErr *runnerCallError
	if errors.As(err, &callErr) {
		code := status.Code(callErr.err)
		return code == codes.Unavailable || code == codes.DeadlineExceeded
	}
	return false
}

// drainTimedOut reports whether rec started draining at cutoff, in Unix
// seconds, or before.
func drainTimedOut(rec *store.SandboxRecord, cutoff int64) bool {
	return rec.IsDraining() && rec.DrainingSince <= cutoff
}
