// Tests stop and start, which depend on what the adapter keeps on a stop.

package remote

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// stoppedRuntime returns a runtime with a sandbox that is stopped on an adapter
// with the given stop_keeps, and that reports kept on a start.
func stoppedRuntime(t *testing.T, stopKeeps, kept pb.StopKeeps) (*Runtime, *fakeAdapter) {
	t.Helper()
	daemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL)
	adapter.info.StopKeeps, adapter.kept = stopKeeps, kept
	runtime := prepareTestRuntime(t, adapter)
	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil); err != nil {
		t.Fatal(err)
	}
	if err := runtime.StopSandbox(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	return runtime, adapter
}

func TestStopAndStartReportWhatTheStopKept(t *testing.T) {
	const files, memory, nothing = pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_MEMORY, pb.StopKeeps_STOP_KEEPS_NOTHING
	cases := []struct {
		name          string
		stopKeeps     pb.StopKeeps
		kept          pb.StopKeeps
		wantRecovered bool
		wantGone      bool
	}{
		{"files kept", files, files, false, false},
		{"memory kept", memory, memory, false, false},
		{"only files kept after a memory stop is a crash recovery", memory, files, true, false},
		{"more than a stop keeps is no recovery", files, memory, false, false},
		{"files lost", files, nothing, false, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			runtime, adapter := stoppedRuntime(t, testCase.stopKeeps, testCase.kept)
			if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
				t.Fatalf("DaemonURL of a stopped sandbox: %v, want not running", err)
			}

			wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
			if testCase.wantGone != errors.Is(err, runnerruntime.ErrSandboxNotFound) || (!testCase.wantGone && err != nil) || wake.Recovered != testCase.wantRecovered {
				t.Fatalf("wake = %+v, %v", wake, err)
			}
			_, urlErr := runtime.DaemonURL(context.Background(), testSandboxID)
			if (urlErr != nil) != testCase.wantGone || adapter.has(testSandboxID) == testCase.wantGone {
				t.Errorf("DaemonURL error = %v, sandbox on the adapter = %v, want gone = %v", urlErr, adapter.has(testSandboxID), testCase.wantGone)
			}
		})
	}
}

func TestFailedDeleteOfLostFilesIsRepeatedByTheNextStart(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	adapter.mutex.Lock()
	adapter.deleteErrors = []error{status.Error(codes.Internal, "delete failed")}
	adapter.mutex.Unlock()

	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("first wake error = %v, want an error that is not not found", err)
	}
	// The adapter now says RUNNING, but the runner must not serve the blank sandbox.
	if _, found := runtime.lookup(testSandboxID); !found {
		t.Fatal("the runner forgot the sandbox")
	}
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error = %v, want not running", err)
	}

	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("second wake error = %v, want not found", err)
	}
	if _, found := runtime.lookup(testSandboxID); found || adapter.has(testSandboxID) {
		t.Errorf("after the repeated delete: tracked = %v, on the adapter = %v", found, adapter.has(testSandboxID))
	}
}

func TestDaemonURLDropsASandboxTheAdapterLost(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
	adapter.mutex.Lock()
	delete(adapter.stateByID, testSandboxID)
	adapter.mutex.Unlock()

	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("error = %v, want not found", err)
	}
	if _, found := runtime.lookup(testSandboxID); found {
		t.Error("the runner kept the sandbox")
	}
}

func TestConcurrentWakesShareOneStart(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_MEMORY, pb.StopKeeps_STOP_KEEPS_FILES) // a recovery
	adapter.mutex.Lock()
	adapter.startReached, adapter.startRelease = make(chan struct{}, 1), make(chan struct{})
	adapter.mutex.Unlock()

	var wakes, callers sync.WaitGroup
	recovered := make(chan bool, 5)
	callers.Add(cap(recovered))
	for range cap(recovered) {
		wakes.Add(1)
		go func() {
			defer wakes.Done()
			callers.Done()
			wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
			recovered <- err == nil && wake.Recovered
		}()
	}
	// The held start outlasts the moment the callers need to reach EnsureSandboxRunning.
	<-adapter.startReached
	callers.Wait()
	close(adapter.startRelease)
	wakes.Wait()
	close(recovered)

	for wasRecovered := range recovered {
		if !wasRecovered {
			t.Error("a caller was not told of the recovery")
		}
	}
	if starts := adapter.startCount(); starts != 1 {
		t.Errorf("starts = %d, want 1", starts)
	}
}

func TestFailedStopLeavesNoCachedEndpoint(t *testing.T) {
	daemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL)
	adapter.info.StopKeeps, adapter.kept = pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES
	runtime := prepareTestRuntime(t, adapter)
	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil); err != nil {
		t.Fatal(err)
	}
	adapter.mutex.Lock()
	adapter.stopError = status.Error(codes.Internal, "stop failed")
	adapter.mutex.Unlock()

	if err := runtime.StopSandbox(context.Background(), testSandboxID); err == nil {
		t.Fatal("StopSandbox succeeded")
	}
	// The adapter still runs the sandbox, but the runner must wake it, not serve a URL it cannot vouch for.
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error = %v, want not running", err)
	}
	if wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err != nil || wake.Recovered {
		t.Errorf("wake = %+v, %v; want a plain wake", wake, err)
	}
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); err != nil {
		t.Errorf("DaemonURL after the wake: %v", err)
	}
}

func TestStopIgnoresACallerThatHangsUp(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := runtime.StopSandbox(ctx, testSandboxID); err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	if adapter.stateByID[testSandboxID] != pb.SandboxState_SANDBOX_STATE_STOPPED {
		t.Errorf("adapter state = %v, want stopped", adapter.stateByID[testSandboxID])
	}
}

func TestRunningSandboxWithoutEndpointIsWokenNotServed(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
	adapter.mutex.Lock()
	adapter.stateByID[testSandboxID] = pb.SandboxState_SANDBOX_STATE_RUNNING // a wake that failed after the adapter started it
	adapter.mutex.Unlock()

	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error = %v, want not running", err)
	}
}

func TestStopDuringAStartLeavesNoEndpoint(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
	adapter.mutex.Lock()
	adapter.startReached, adapter.startRelease = make(chan struct{}, 1), make(chan struct{})
	adapter.mutex.Unlock()

	wakeErr := make(chan error, 1)
	go func() {
		_, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
		wakeErr <- err
	}()
	<-adapter.startReached
	if err := runtime.StopSandbox(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	close(adapter.startRelease)

	if err := <-wakeErr; !errors.Is(err, errStoppedDuringStart) {
		t.Errorf("wake error = %v, want %v", err, errStoppedDuringStart)
	}
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error = %v, want not running", err)
	}
}

func TestWakeDuringAStopLeavesNoEndpointAfterTheStop(t *testing.T) {
	daemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL)
	adapter.info.StopKeeps, adapter.kept = pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES
	runtime := prepareTestRuntime(t, adapter)
	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil); err != nil {
		t.Fatal(err)
	}
	adapter.mutex.Lock()
	adapter.stopReached, adapter.stopRelease = make(chan struct{}, 1), make(chan struct{})
	adapter.mutex.Unlock()

	stopResult := make(chan error, 1)
	go func() { stopResult <- runtime.StopSandbox(context.Background(), testSandboxID) }()
	<-adapter.stopReached
	// The adapter still runs the sandbox, so this wake succeeds and caches an endpoint.
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Fatalf("DaemonURL error during the stop = %v, want not running", err)
	}
	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err != nil {
		t.Fatalf("wake during the stop: %v", err)
	}
	close(adapter.stopRelease)
	if err := <-stopResult; err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}

	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error after the stop = %v, want not running", err)
	}
}

func TestFailedRecoveryIsStillReportedAsOne(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_MEMORY, pb.StopKeeps_STOP_KEEPS_FILES)
	refusingDaemon, _, _ := startFakeDaemon(t, http.StatusUnauthorized)
	adapter.mutex.Lock()
	adapter.daemonBaseURL = refusingDaemon.URL
	adapter.mutex.Unlock()

	wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
	if !errors.Is(err, errEndpointHeadersWrong) || !wake.Recovered {
		t.Errorf("wake = %+v, %v; want a failed recovery", wake, err)
	}
}

func TestDeleteDuringAWakeMakesTheWakeReportTheSandboxGone(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
	adapter.mutex.Lock()
	adapter.startReached, adapter.startRelease = make(chan struct{}, 1), make(chan struct{})
	adapter.mutex.Unlock()

	wakeErr := make(chan error, 1)
	go func() {
		_, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
		wakeErr <- err
	}()
	<-adapter.startReached
	if err := runtime.DeleteSandbox(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	close(adapter.startRelease)

	if err := <-wakeErr; !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("wake error = %v, want not found", err)
	}
}

func TestStartRefusesAnAdapterThatReportsNoKept(t *testing.T) {
	runtime, _ := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_UNSPECIFIED)

	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); !errors.Is(err, errAdapterNoKept) {
		t.Errorf("wake error = %v, want %v", err, errAdapterNoKept)
	}
}

func TestDaemonURLRefusesAnUnspecifiedSandboxState(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
	adapter.mutex.Lock()
	adapter.stateByID[testSandboxID] = pb.SandboxState_SANDBOX_STATE_UNSPECIFIED
	adapter.mutex.Unlock()

	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, errAdapterState) {
		t.Errorf("DaemonURL error = %v, want %v", err, errAdapterState)
	}
}

func TestDaemonURLReportsAnAdapterThatCannotBeReachedAsUnavailable(t *testing.T) {
	cases := map[string]error{
		"unavailable": status.Error(codes.Unavailable, "adapter down"),
		"internal":    status.Error(codes.Internal, "adapter failed"),
	}
	for name, adapterError := range cases {
		t.Run(name, func(t *testing.T) {
			runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
			adapter.mutex.Lock()
			adapter.getSandboxError = adapterError
			adapter.mutex.Unlock()
			// The runner repeats an unavailable adapter until the context ends.
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()

			if _, err := runtime.DaemonURL(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNetworkUnavailable) {
				t.Errorf("DaemonURL error = %v, want %v", err, runnerruntime.ErrSandboxNetworkUnavailable)
			}
			if _, found := runtime.lookup(testSandboxID); !found {
				t.Error("the runner forgot the sandbox")
			}
		})
	}
}

func TestStopAndStartForgetASandboxTheAdapterDoesNotKnow(t *testing.T) {
	notFound := status.Error(codes.NotFound, "unknown sandbox")
	t.Run("stop", func(t *testing.T) {
		runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
		adapter.mutex.Lock()
		adapter.stopError = notFound
		adapter.mutex.Unlock()

		if err := runtime.StopSandbox(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
			t.Errorf("StopSandbox error = %v, want not found", err)
		}
		if _, found := runtime.lookup(testSandboxID); found {
			t.Error("the runner kept the sandbox")
		}
	})
	t.Run("start", func(t *testing.T) {
		runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES)
		adapter.mutex.Lock()
		adapter.startError = notFound
		adapter.mutex.Unlock()

		if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
			t.Errorf("wake error = %v, want not found", err)
		}
		if _, found := runtime.lookup(testSandboxID); found {
			t.Error("the runner kept the sandbox")
		}
	})
}
