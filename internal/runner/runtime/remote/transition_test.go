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

// failNextDeletes makes the next count deletes on the adapter fail.
func failNextDeletes(adapter *fakeAdapter, count int) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	for range count {
		adapter.deleteErrors = append(adapter.deleteErrors, status.Error(codes.Internal, "delete failed"))
	}
}

// A sandbox whose files are lost only gets its delete repeated, by every call
// that finds it, until the delete works.
func TestFailedDeleteOfLostFilesIsRepeatedByEveryCall(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(*Runtime) error{
		"start": func(runtime *Runtime) error {
			_, err := runtime.EnsureSandboxRunning(ctx, testSandboxID)
			return err
		},
		"stop": func(runtime *Runtime) error { return runtime.StopSandbox(ctx, testSandboxID) },
		"GetSandboxInfo": func(runtime *Runtime) error {
			_, err := runtime.GetSandboxInfo(ctx, testSandboxID)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
			failNextDeletes(adapter, 2) // the start's, and the call's
			if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
				t.Fatalf("first wake error = %v, want an error that is not not found", err)
			}

			if err := call(runtime); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
				t.Fatalf("call error = %v, want the failed delete", err)
			}
			if _, found := runtime.lookup(testSandboxID); !found || !adapter.has(testSandboxID) {
				t.Fatalf("after the failed delete: tracked = %v, on the adapter = %v; want both", found, adapter.has(testSandboxID))
			}
			// Neither a stop nor a start reached the adapter: the delete is all that is repeated.
			adapter.mutex.Lock()
			state := adapter.stateByID[testSandboxID]
			adapter.mutex.Unlock()
			if adapter.startCount() != 1 || state != pb.SandboxState_SANDBOX_STATE_RUNNING {
				t.Errorf("starts = %d, adapter state = %v; want the one start, and no stop", adapter.startCount(), state)
			}

			if err := call(runtime); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
				t.Fatalf("repeated call error = %v, want not found", err)
			}
			if _, found := runtime.lookup(testSandboxID); found || adapter.has(testSandboxID) {
				t.Errorf("after the repeated delete: tracked = %v, on the adapter = %v", found, adapter.has(testSandboxID))
			}
		})
	}
}

// DaemonURL makes no call for it, so each request does not start a delete of its
// own. The proxy wakes the sandbox, and the wake repeats the delete.
func TestDaemonURLOfLostFilesMakesNoCallAndTheWakeRepeatsTheDelete(t *testing.T) {
	ctx := context.Background()
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	failNextDeletes(adapter, 2) // the first wake's, and the second's
	if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("first wake error = %v, want an error that is not not found", err)
	}

	_, deletesBefore := adapter.seen()
	if _, err := runtime.DaemonURL(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error = %v, want %v", err, runnerruntime.ErrSandboxNotRunning)
	}
	if _, deletes := adapter.seen(); len(deletes) != len(deletesBefore) {
		t.Errorf("deletes = %d after DaemonURL, want %d", len(deletes), len(deletesBefore))
	}

	if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("second wake error = %v, want the failed delete", err)
	}
	if _, found := runtime.lookup(testSandboxID); !found || !adapter.has(testSandboxID) {
		t.Fatalf("after the failed delete: tracked = %v, on the adapter = %v; want both", found, adapter.has(testSandboxID))
	}
	if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("third wake error = %v, want not found", err)
	}
	if _, found := runtime.lookup(testSandboxID); found || adapter.has(testSandboxID) {
		t.Errorf("after the repeated delete: tracked = %v, on the adapter = %v", found, adapter.has(testSandboxID))
	}
}

// Requests that arrive together, each doing what the proxy does, share one delete.
func TestConcurrentRequestsForLostFilesRunOneDeleteAtATime(t *testing.T) {
	ctx := context.Background()
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	failNextDeletes(adapter, 100) // more than the test needs: the delete keeps failing
	if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); err == nil {
		t.Fatal("first wake succeeded")
	}
	adapter.mutex.Lock()
	adapter.deleteDelay = 50 * time.Millisecond
	adapter.mutex.Unlock()

	var requests sync.WaitGroup
	for range 8 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			if _, err := runtime.DaemonURL(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
				t.Errorf("DaemonURL error = %v, want %v", err, runnerruntime.ErrSandboxNotRunning)
				return
			}
			if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
				t.Errorf("wake error = %v, want the failed delete", err)
			}
		}()
	}
	requests.Wait()

	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	if adapter.maxActiveDeletes != 1 {
		t.Errorf("most deletes at once = %d, want 1", adapter.maxActiveDeletes)
	}
}

// A stop that the adapter accepts, and a start that reports FILES for the blank
// sandbox, must not bring it back under the old ID.
func TestFailedDeleteOfLostFilesNeverServesTheBlankSandboxAfterAStopAndStart(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	failNextDeletes(adapter, 2) // the start's, and the stop's
	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("first wake error = %v, want an error that is not not found", err)
	}
	// The idle sweep stops the sandbox. The runner must repeat the delete, which fails again.
	if err := runtime.StopSandbox(context.Background(), testSandboxID); err == nil || errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("StopSandbox error = %v, want the failed delete", err)
	}
	adapter.mutex.Lock()
	adapter.stateByID[testSandboxID] = pb.SandboxState_SANDBOX_STATE_STOPPED // a stop the adapter accepts
	adapter.kept = pb.StopKeeps_STOP_KEEPS_FILES
	adapter.mutex.Unlock()

	wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
	if !errors.Is(err, runnerruntime.ErrSandboxNotFound) || wake != (runnerruntime.WakeResult{}) {
		t.Fatalf("wake = %+v, %v; want not found and no wake result", wake, err)
	}
	if _, found := runtime.lookup(testSandboxID); found || adapter.has(testSandboxID) {
		t.Errorf("tracked = %v, on the adapter = %v; want neither", found, adapter.has(testSandboxID))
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

func TestFindEndpointHeadersAreThoseOfTheEndpointAtTheURL(t *testing.T) {
	firstDaemon, _, _ := startFakeDaemon(t, http.StatusOK)
	secondDaemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(firstDaemon.URL)
	adapter.info.StopKeeps, adapter.kept = pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES
	adapter.daemonHeaders = map[string]string{"X-Gateway-Key": "first"}
	runtime := prepareTestRuntime(t, adapter)
	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil); err != nil {
		t.Fatal(err)
	}

	firstURL, err := runtime.DaemonURL(context.Background(), testSandboxID)
	if err != nil {
		t.Fatal(err)
	}

	if got := runtime.FindEndpointHeaders(testSandboxID, firstURL)["X-Gateway-Key"]; got != "first" {
		t.Errorf("headers for the endpoint's URL: X-Gateway-Key = %q, want first", got)
	}
	if got := runtime.FindEndpointHeaders(testSandboxID, secondDaemon.URL); got != nil {
		t.Errorf("headers for another URL = %v, want none", got)
	}
	if got := runtime.FindEndpointHeaders("unknown", firstURL); got != nil {
		t.Errorf("headers of an unknown sandbox = %v, want none", got)
	}

	// A stop drops the endpoint. The wake after it gets another one from the adapter.
	if err := runtime.StopSandbox(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	if got := runtime.FindEndpointHeaders(testSandboxID, firstURL); got != nil {
		t.Errorf("headers after the stop = %v, want none", got)
	}
	adapter.mutex.Lock()
	adapter.daemonBaseURL, adapter.daemonHeaders = secondDaemon.URL, map[string]string{"X-Gateway-Key": "second"}
	adapter.mutex.Unlock()
	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	secondURL, err := runtime.DaemonURL(context.Background(), testSandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if got := runtime.FindEndpointHeaders(testSandboxID, firstURL); got != nil {
		t.Errorf("headers for the replaced endpoint's URL = %v, want none", got)
	}
	if got := runtime.FindEndpointHeaders(testSandboxID, secondURL)["X-Gateway-Key"]; got != "second" {
		t.Errorf("headers for the new endpoint's URL: X-Gateway-Key = %q, want second", got)
	}

	runtime.markFilesLost(testSandboxID)
	if got := runtime.FindEndpointHeaders(testSandboxID, secondURL); got != nil {
		t.Errorf("headers of a sandbox with lost files = %v, want none", got)
	}
}
