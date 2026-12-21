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
		{"files lost after a memory stop", memory, nothing, false, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			runtime, adapter := stoppedRuntime(t, testCase.stopKeeps, testCase.kept)
			if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) || errors.Is(err, runnerruntime.ErrSandboxEndpointUnverified) {
				t.Fatalf("DaemonURL of a stopped sandbox: %v, want not running and not endpoint unverified", err)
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

// A sandbox with lost files stays tracked until its delete ends.
func TestStartThatFindsTheFilesLostKeepsTheSandboxUntilTheDeleteEnds(t *testing.T) {
	ctx := context.Background()
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	adapter.mutex.Lock()
	adapter.deleteReached, adapter.deleteRelease = make(chan struct{}, 1), make(chan struct{})
	adapter.mutex.Unlock()

	const wakeCount = 4
	wakeErrors := make(chan error, wakeCount)
	wake := func() {
		_, err := runtime.EnsureSandboxRunning(ctx, testSandboxID)
		wakeErrors <- err
	}
	go wake()
	<-adapter.deleteReached
	if _, found := runtime.lookup(testSandboxID); !found {
		t.Error("the runner forgot the sandbox before the delete ended")
	}
	callsDuringDelete := adapter.callCount()
	if _, err := runtime.CreateSandbox(ctx, testSandboxID, nil); err == nil {
		t.Error("a create of the same ID was accepted during the delete")
	}
	if calls := adapter.callCount(); calls != callsDuringDelete {
		t.Errorf("adapter calls made by the refused create = %d, want none", calls-callsDuringDelete)
	}
	for range wakeCount - 1 {
		go wake()
	}
	select {
	case err := <-wakeErrors:
		t.Errorf("a wake returned before the delete ended: %v", err)
	default:
	}
	close(adapter.deleteRelease)

	for range wakeCount {
		if err := <-wakeErrors; !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
			t.Errorf("wake error = %v, want not found", err)
		}
	}
	if _, found := runtime.lookup(testSandboxID); found {
		t.Error("the runner kept the sandbox after the delete")
	}
	if _, deletes := adapter.seen(); len(deletes) != 1 || deletes[0] != testSandboxID {
		t.Errorf("deletes = %v, want one of %s", deletes, testSandboxID)
	}
	if calls := adapter.callCount(); calls != callsDuringDelete {
		t.Errorf("adapter calls after the delete started = %d, want none", calls-callsDuringDelete)
	}
	if adapter.startCount() != 1 || adapter.has(testSandboxID) {
		t.Errorf("starts = %d, sandbox on the adapter = %v; want one start and no sandbox", adapter.startCount(), adapter.has(testSandboxID))
	}
}

// A failed delete is not repeated.
func TestFailedDeleteAfterLostFilesDoesNotBringTheSandboxBack(t *testing.T) {
	ctx := context.Background()
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	failNextDeletes(adapter, 1)

	if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("wake error = %v, want not found", err)
	}
	if _, deletes := adapter.seen(); len(deletes) != 1 || deletes[0] != testSandboxID {
		t.Fatalf("deletes = %v, want one of %s", deletes, testSandboxID)
	}
	if !adapter.has(testSandboxID) {
		t.Fatal("the delete worked, so the test checks nothing")
	}
	if _, found := runtime.lookup(testSandboxID); found {
		t.Error("the runner kept the sandbox after the failed delete")
	}
	callsAfterWake := adapter.callCount()

	requireNotFoundWithoutAdapterCalls(t, runtime, adapter)
	if _, err := runtime.EnsureSandboxRunning(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("second wake error = %v, want not found", err)
	}
	if calls := adapter.callCount(); calls != callsAfterWake {
		t.Errorf("adapter calls after the failed delete = %d, want none", calls-callsAfterWake)
	}
}

// requireNotFoundWithoutAdapterCalls checks that lookups say not found without an adapter call.
func requireNotFoundWithoutAdapterCalls(t *testing.T, runtime *Runtime, adapter *fakeAdapter) {
	t.Helper()
	ctx := context.Background()
	callsBefore := adapter.callCount()
	if _, err := runtime.DaemonURL(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("DaemonURL error = %v, want not found", err)
	}
	if err := runtime.StopSandbox(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("StopSandbox error = %v, want not found", err)
	}
	if _, err := runtime.GetSandboxInfo(ctx, testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("GetSandboxInfo error = %v, want not found", err)
	}
	if calls := adapter.callCount(); calls != callsBefore {
		t.Errorf("adapter calls = %d, want none", calls-callsBefore)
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
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxEndpointUnverified) {
		t.Errorf("DaemonURL error = %v, want endpoint unverified", err)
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

	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxEndpointUnverified) || !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("DaemonURL error = %v, want endpoint unverified, which is also not running", err)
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
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxEndpointUnverified) {
		t.Errorf("DaemonURL error = %v, want endpoint unverified", err)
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
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxEndpointUnverified) {
		t.Fatalf("DaemonURL error during the stop = %v, want endpoint unverified", err)
	}
	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err != nil {
		t.Fatalf("wake during the stop: %v", err)
	}
	close(adapter.stopRelease)
	if err := <-stopResult; err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}

	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) || errors.Is(err, runnerruntime.ErrSandboxEndpointUnverified) {
		t.Errorf("DaemonURL error after the stop = %v, want not running and not endpoint unverified", err)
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
}
