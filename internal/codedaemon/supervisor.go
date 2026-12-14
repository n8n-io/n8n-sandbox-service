// This file starts the shared runtime on demand, stops it on Close, and
// registers tasks with it.

package codedaemon

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// supervisor owns the shared runtime. It starts the worker on first use and
// never restarts it.
type supervisor struct {
	cfg Config

	workerMu       sync.Mutex
	startupTimeout time.Duration // how long a started worker has to report ready
	worker         *worker       // started lazily and never replaced once set
	startFailed    bool          // set when the worker could not be started; it is not retried
	closed         bool          // prevents starting a worker after Close
}

func newSupervisor(cfg Config) *supervisor {
	return &supervisor{cfg: cfg, startupTimeout: workerStartupTimeout}
}

// isHealthy is true before the worker starts. It is false once closed, the
// worker fails to start, or the worker stops.
func (s *supervisor) isHealthy() bool {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	return !s.closed && !s.startFailed && (s.worker == nil || !s.worker.isStopped())
}

// requestCancel asks the worker to cancel a running task. It returns false if
// no worker runs the task.
func (s *supervisor) requestCancel(id string) bool {
	s.workerMu.Lock()
	runtimeWorker := s.worker
	s.workerMu.Unlock()
	return runtimeWorker != nil && runtimeWorker.requestCancel(id)
}

// getWorker starts the shared runtime on demand and waits until it is ready to accept commands.
func (s *supervisor) getWorker(ctx context.Context) (*worker, error) {
	s.workerMu.Lock()
	if s.closed || s.startFailed {
		s.workerMu.Unlock()
		return nil, errWorkerUnavailable
	}
	if s.worker == nil {
		runtimeWorker, err := startWorker(s.cfg, s.startupTimeout)
		if err != nil {
			// Like a runtime that stops, a failed start is not retried.
			s.startFailed = true
			s.workerMu.Unlock()
			return nil, fmt.Errorf("start runtime: %w", err)
		}
		s.worker = runtimeWorker
	}
	runtimeWorker := s.worker
	s.workerMu.Unlock()
	select {
	case <-runtimeWorker.stopped:
		return nil, errWorkerUnavailable
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-runtimeWorker.ready:
		if runtimeWorker.isStopped() {
			return nil, errWorkerUnavailable
		}
		return runtimeWorker, nil
	}
}

// close prevents worker startup and waits for any existing worker to exit and be reaped.
func (s *supervisor) close() {
	s.workerMu.Lock()
	s.closed = true
	runtimeWorker := s.worker
	s.workerMu.Unlock()
	if runtimeWorker != nil {
		runtimeWorker.kill()
		<-runtimeWorker.done
	}
}

// register starts the shared runtime if needed and registers a result
// receiver for the task. The caller then sends the start command with
// execution.start.
func (s *supervisor) register(ctx context.Context, id string, timeout time.Duration) (*execution, error) {
	runtimeWorker, err := s.getWorker(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return runtimeWorker.register(id, time.Now().Add(timeout))
}
