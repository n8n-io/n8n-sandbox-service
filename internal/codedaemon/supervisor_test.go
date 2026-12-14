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

func TestDispatchRejectsActiveTaskID(t *testing.T) {
	daemon := testDaemon(t, Config{})
	dir := daemon.cfg.WorkDir
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	taskExecution, err := daemon.supervisor.dispatch(t.Context(), "same", dir, daemon.cfg.taskTimeout(0), daemon.markDispatched)
	if err != nil {
		t.Fatal(err)
	}
	defer taskExecution.close()
	if _, err := daemon.supervisor.dispatch(t.Context(), "same", dir, daemon.cfg.taskTimeout(0), daemon.markDispatched); !errors.Is(err, errDuplicateTask) {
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
	if _, err := daemon.supervisor.dispatch(t.Context(), "first", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0), daemon.markDispatched); err == nil || errors.Is(err, errWorkerUnavailable) {
		t.Fatalf("want the start error, got %v", err)
	}
	probe := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if probe.Code != http.StatusServiceUnavailable {
		t.Fatalf("worker failed to start but health probe returned %d", probe.Code)
	}
	if _, err := daemon.supervisor.dispatch(t.Context(), "second", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0), daemon.markDispatched); !errors.Is(err, errWorkerUnavailable) {
		t.Fatalf("unexpected dispatch error: %v", err)
	}
}

func TestUnreadyWorkerIsStoppedAfterCallerGivesUp(t *testing.T) {
	daemon := testDaemon(t, Config{RuntimeCommand: []string{"/bin/sleep", "60"}})
	daemon.supervisor.startupTimeout = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := daemon.supervisor.dispatch(ctx, "first", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0), daemon.markDispatched); !errors.Is(err, context.DeadlineExceeded) {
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
