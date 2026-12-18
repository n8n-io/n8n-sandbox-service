// This file gives the tasks of a code sandbox a grace period to end before a
// DeleteSandbox call removes the sandbox.

package runner

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// maxDrainWaitsPerSandbox caps the DeleteSandbox calls that wait for the
// daemon of one sandbox. Bounded, because a wait holds a connection to the
// daemon until the daemon has drained or the grace period ends.
const maxDrainWaitsPerSandbox = 1

// daemonDrainClient sends the drain request to a code daemon. It has no
// timeout: the grace period of each call bounds its request.
var daemonDrainClient = &http.Client{Transport: runnerruntime.NoProxyTransport, CheckRedirect: runnerruntime.RefuseRedirect}

func (s *SandboxControlGRPC) drainWaitLimiter() *limits.KeyedLimiter {
	s.drainWaitsOnce.Do(func() {
		s.drainWaits = limits.NewKeyedLimiter(maxDrainWaitsPerSandbox)
	})
	return s.drainWaits
}

// awaitDrain gives the daemon of the sandbox at most gracePeriod to drain. It
// reports whether the sandbox has nothing left to wait for: its daemon has
// drained, or the sandbox is not running. With no error, the caller can
// remove the sandbox: a false answer means the grace period ended first, or
// the runtime does not have the sandbox. With an error, the caller must
// remove nothing. It never starts a sandbox that is not running. A grace
// period of 0 answers false at once.
func (s *SandboxControlGRPC) awaitDrain(ctx context.Context, sandboxID string, gracePeriod time.Duration) (bool, error) {
	if gracePeriod <= 0 {
		return false, nil
	}
	if !s.drainWaitLimiter().TryAcquire(sandboxID) {
		return false, status.Error(codes.ResourceExhausted, "too many deletes wait for this sandbox")
	}
	defer s.drainWaitLimiter().Release(sandboxID)

	daemonURL, err := s.Runtime.DaemonURL(ctx, sandboxID)
	if errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		// A stop or a crash already ended its tasks and its daemon.
		return true, nil
	}
	if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		// Not final: a runtime also answers this during a removal. The
		// removal decides.
		return false, nil
	}
	if err != nil {
		slog.WarnContext(ctx, "delete sandbox: daemon lookup failed", "sandbox_id", sandboxID, "err", err)
		return false, status.Error(codes.Unavailable, "sandbox daemon unavailable")
	}
	return drainDaemon(ctx, sandboxID, daemonURL, gracePeriod)
}

// drainDaemon asks the code daemon at daemonURL to drain, and waits at most
// gracePeriod for its answer. It reports whether the daemon has drained. A
// false answer with no error means the grace period ended first. The request
// carries no header of the caller. A caller that leaves ends the wait with an
// error, and the daemon stays draining.
func drainDaemon(ctx context.Context, sandboxID, daemonURL string, gracePeriod time.Duration) (bool, error) {
	target, err := url.Parse(daemonURL)
	if err != nil {
		return false, status.Error(codes.Internal, "invalid daemon url")
	}
	target.Path = "/"
	graceCtx, cancel := context.WithTimeout(ctx, gracePeriod)
	defer cancel()
	request, err := http.NewRequestWithContext(graceCtx, http.MethodDelete, target.String(), nil)
	if err != nil {
		return false, status.Error(codes.Internal, "invalid daemon url")
	}
	response, err := daemonDrainClient.Do(request)
	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			return false, toGRPCError(callerErr)
		}
		if graceCtx.Err() != nil {
			return false, nil
		}
		slog.WarnContext(ctx, "delete sandbox: drain request failed", "sandbox_id", sandboxID, "err", err)
		return false, status.Error(codes.Unavailable, "sandbox daemon unavailable")
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		slog.WarnContext(ctx, "delete sandbox: daemon refused the drain", "sandbox_id", sandboxID, "status", response.StatusCode)
		return false, status.Error(codes.Unavailable, "sandbox daemon refused the drain")
	}
	return true, nil
}

// removeSandbox removes the sandbox from the runtime, and reports whether the
// runtime had it. Calls for one sandbox that overlap share one removal and
// its result: during a removal, a runtime can answer "not found" to a second
// one, and that answer is wrong when the first removal fails.
func (s *SandboxControlGRPC) removeSandbox(ctx context.Context, sandboxID string) (bool, error) {
	_, err, _ := s.removals.Do(sandboxID, func() (any, error) {
		start := time.Now()
		// Without the caller's deadline or cancellation, each runtime under its own
		// budget: an API that stops waiting may already have dropped its record,
		// and a delete cut short would leave the sandbox behind.
		err := s.Runtime.DeleteSandbox(context.WithoutCancel(ctx), sandboxID)
		s.Rec.ObserveContainerOp(metrics.OpDelete, err == nil, time.Since(start))
		return nil, err
	})
	if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		return false, nil
	}
	return err == nil, err
}
