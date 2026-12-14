package codedaemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// dispatchTask registers the task with the runtime and sends it the start
// command, without a task registry entry.
func dispatchTask(ctx context.Context, daemon *Daemon, id, dir string, timeout time.Duration) (*execution, error) {
	taskExecution, err := daemon.supervisor.register(ctx, id, timeout)
	if err != nil {
		return nil, err
	}
	if err := taskExecution.start(dir); err != nil {
		return nil, err
	}
	return taskExecution, nil
}

func TestDispatchRejectsActiveTaskID(t *testing.T) {
	daemon := testDaemon(t, Config{})
	dir := daemon.cfg.WorkDir
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	taskExecution, err := dispatchTask(t.Context(), daemon, "same", dir, daemon.cfg.taskTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer taskExecution.close()
	if _, err := dispatchTask(t.Context(), daemon, "same", dir, daemon.cfg.taskTimeout(0)); !errors.Is(err, errDuplicateTask) {
		t.Fatalf("duplicate dispatch: %v", err)
	}
	taskExecution.worker.mu.Lock()
	registered := taskExecution.worker.executionsByTaskID["same"]
	taskExecution.worker.mu.Unlock()
	if registered != taskExecution {
		t.Fatal("duplicate dispatch replaced the active receiver")
	}
}

func TestFailedWorkerStartIsUnhealthyAndNotRetried(t *testing.T) {
	daemon := testDaemon(t, Config{RuntimeCommand: []string{filepath.Join(t.TempDir(), "missing")}})
	if _, err := dispatchTask(t.Context(), daemon, "first", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0)); err == nil || errors.Is(err, errWorkerUnavailable) {
		t.Fatalf("want the start error, got %v", err)
	}
	probe := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if probe.Code != http.StatusServiceUnavailable {
		t.Fatalf("worker failed to start but health probe returned %d", probe.Code)
	}
	if _, err := dispatchTask(t.Context(), daemon, "second", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0)); !errors.Is(err, errWorkerUnavailable) {
		t.Fatalf("unexpected dispatch error: %v", err)
	}
}

func TestUnreadyWorkerIsStoppedAfterCallerGivesUp(t *testing.T) {
	daemon := testDaemon(t, Config{RuntimeCommand: []string{"/bin/sleep", "60"}})
	daemon.supervisor.startupTimeout = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := dispatchTask(ctx, daemon, "first", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected dispatch error: %v", err)
	}
	daemon.supervisor.workerMu.Lock()
	runtimeWorker := daemon.supervisor.worker
	daemon.supervisor.workerMu.Unlock()
	select {
	case <-runtimeWorker.done:
	case <-time.After(5 * time.Second):
		t.Fatal("unready runtime was not stopped")
	}
	probe := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if probe.Code != http.StatusServiceUnavailable {
		t.Fatalf("runtime never became ready but health probe returned %d", probe.Code)
	}
}
