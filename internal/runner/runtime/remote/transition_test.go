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
	daemon, _ := startFakeDaemon(t, http.StatusOK)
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

func TestStartReportsASandboxGoneWhenTheDeleteOfItsLostFilesFails(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_NOTHING)
	adapter.mutex.Lock()
	adapter.deleteErrors = []error{status.Error(codes.Internal, "delete failed")}
	adapter.mutex.Unlock()

	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Fatalf("wake error = %v, want not found", err)
	}
	// The adapter now says RUNNING, but the runner must not serve the blank sandbox.
	if _, err := runtime.DaemonURL(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("DaemonURL error = %v, want not found", err)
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
	if _, found := runtime.FindDaemonToken(testSandboxID); found {
		t.Error("the runner kept the token")
	}
}

func TestConcurrentWakesShareOneStart(t *testing.T) {
	runtime, adapter := stoppedRuntime(t, pb.StopKeeps_STOP_KEEPS_MEMORY, pb.StopKeeps_STOP_KEEPS_FILES) // a recovery
	adapter.mutex.Lock()
	adapter.startDelay = 300 * time.Millisecond
	adapter.mutex.Unlock()

	var wakes sync.WaitGroup
	recovered := make(chan bool, 5)
	for range cap(recovered) {
		wakes.Add(1)
		go func() {
			defer wakes.Done()
			wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID)
			recovered <- err == nil && wake.Recovered
		}()
	}
	wakes.Wait()
	close(recovered)

	for wasRecovered := range recovered {
		if !wasRecovered {
			t.Error("a caller was not told of the recovery")
		}
	}
	if adapter.startsCount != 1 {
		t.Errorf("starts = %d, want 1", adapter.startsCount)
	}
}
