package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/grpc/pb"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	"github.com/n8n-io/sandbox-service/internal/runner/cordon"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const drainSandboxID = "11111111-1111-4111-8111-111111111111"

// removalRuntime counts the removals and gives each one the same result.
type removalRuntime struct {
	fakeRuntime
	removeErr error
	removals  atomic.Int32
}

func (r *removalRuntime) DeleteSandbox(context.Context, string) error {
	r.removals.Add(1)
	return r.removeErr
}

func newDrainControl(rt runnerruntime.Runtime) *SandboxControlGRPC {
	return &SandboxControlGRPC{
		Runtime: rt,
		Cfg:     &config.Config{APIKeys: map[string]struct{}{"runner-key": {}}, SandboxKinds: generalKinds},
		Rec:     metrics.NewRunnerRecorder(false),
		Cordon:  cordon.New(),
	}
}

func controlContext(t *testing.T) context.Context {
	t.Helper()
	return metadata.NewIncomingContext(t.Context(), metadata.Pairs("x-api-key", "runner-key", "traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"))
}

func deleteWithGracePeriod(ctx context.Context, srv *SandboxControlGRPC, seconds uint32) (*pb.DeleteSandboxResponse, error) {
	return srv.DeleteSandbox(ctx, &pb.DeleteSandboxRequest{SandboxId: drainSandboxID, GracePeriodSeconds: seconds})
}

// drainingDaemon is a code daemon whose drain answers when release is closed.
type drainingDaemon struct {
	url        string
	release    chan struct{}
	inProgress atomic.Int32
	requests   chan *http.Request // Each request that the daemon got.
}

func newDrainingDaemon(t *testing.T) *drainingDaemon {
	t.Helper()
	daemon := &drainingDaemon{release: make(chan struct{}), requests: make(chan *http.Request, 16)}
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		daemon.requests <- request
		daemon.inProgress.Add(1)
		defer daemon.inProgress.Add(-1)
		select {
		case <-daemon.release:
			writer.WriteHeader(http.StatusNoContent)
		case <-request.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	daemon.url = srv.URL
	return daemon
}

func (d *drainingDaemon) awaitInProgress(t *testing.T, want int32) {
	t.Helper()
	for start := time.Now(); d.inProgress.Load() != want; time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("drain requests in progress = %d, want %d", d.inProgress.Load(), want)
		}
	}
}

// deleteResult is the answer of one DeleteSandbox call.
type deleteResult struct {
	response *pb.DeleteSandboxResponse
	err      error
}

func startDelete(ctx context.Context, srv *SandboxControlGRPC, seconds uint32) <-chan deleteResult {
	result := make(chan deleteResult, 1)
	go func() {
		response, err := deleteWithGracePeriod(ctx, srv, seconds)
		result <- deleteResult{response, err}
	}()
	return result
}

func expectNoAnswer(t *testing.T, result <-chan deleteResult, reason string) {
	t.Helper()
	select {
	case got := <-result:
		t.Fatalf("DeleteSandbox answered %+v, %v %s", got.response, got.err, reason)
	case <-time.After(50 * time.Millisecond):
	}
}

func awaitAnswer(t *testing.T, result <-chan deleteResult) deleteResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteSandbox did not answer")
		return deleteResult{}
	}
}

func TestDeleteSandboxWithoutGracePeriodAsksNoDrain(t *testing.T) {
	daemon := newDrainingDaemon(t)
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonURL: daemon.url}}

	response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 0)
	if err != nil || response.GetDrained() {
		t.Fatalf("DeleteSandbox() = %+v, %v; want drained = false and no error", response, err)
	}
	if got := rt.removals.Load(); got != 1 {
		t.Fatalf("removals = %d, want 1", got)
	}
	if got := len(daemon.requests); got != 0 {
		t.Fatalf("the daemon got %d requests, want 0", got)
	}
}

// A sandbox that the runner does not have is a success, with or without a
// grace period: the call stopped no task.
func TestDeleteSandboxNotFoundIsDrained(t *testing.T) {
	for _, seconds := range []uint32{0, 30} {
		rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonErr: runnerruntime.ErrSandboxNotFound}, removeErr: runnerruntime.ErrSandboxNotFound}

		response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), seconds)
		if err != nil || !response.GetDrained() {
			t.Fatalf("grace period %d: DeleteSandbox() = %+v, %v; want drained = true and no error", seconds, response, err)
		}
		if got := rt.removals.Load(); got != 1 {
			t.Fatalf("grace period %d: removals = %d, want 1: only the removal says that the runner has no sandbox", seconds, got)
		}
	}
}

// "Not found" from the daemon lookup is not final. When the removal then
// finds the sandbox, the call stopped its tasks without a wait.
func TestDeleteSandboxNotFoundByTheLookupOnlyIsNotDrained(t *testing.T) {
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonErr: runnerruntime.ErrSandboxNotFound}}

	response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 30)
	if err != nil || response.GetDrained() {
		t.Fatalf("DeleteSandbox() = %+v, %v; want drained = false and no error", response, err)
	}
}

func TestDeleteSandboxNotRunningIsRemovedWithoutWake(t *testing.T) {
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonErr: runnerruntime.ErrSandboxNotRunning}}

	response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 30)
	if err != nil || !response.GetDrained() {
		t.Fatalf("DeleteSandbox() = %+v, %v; want drained = true and no error", response, err)
	}
	if got := rt.ensureCalls.Load(); got != 0 {
		t.Fatalf("the runner started the sandbox %d times, want 0", got)
	}
	if got := rt.removals.Load(); got != 1 {
		t.Fatalf("removals = %d, want 1", got)
	}
}

// The runner removes the sandbox only after the daemon answers. The drain
// request goes to the root of the daemon and carries no header of the caller.
func TestDeleteSandboxWaitsForTheDaemonThenRemoves(t *testing.T) {
	daemon := newDrainingDaemon(t)
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonURL: daemon.url}}

	result := startDelete(controlContext(t), newDrainControl(rt), 30)
	daemon.awaitInProgress(t, 1)
	expectNoAnswer(t, result, "while the daemon ran a task")
	if got := rt.removals.Load(); got != 0 {
		t.Fatalf("removals during the wait = %d, want 0", got)
	}
	close(daemon.release)

	got := awaitAnswer(t, result)
	if got.err != nil || !got.response.GetDrained() {
		t.Fatalf("DeleteSandbox() = %+v, %v; want drained = true and no error", got.response, got.err)
	}
	if removals := rt.removals.Load(); removals != 1 {
		t.Fatalf("removals = %d, want 1", removals)
	}
	request := <-daemon.requests
	if request.Method != http.MethodDelete || request.URL.Path != "/" {
		t.Fatalf("drain request = %s %s, want DELETE /", request.Method, request.URL.Path)
	}
	for _, header := range []string{"X-Api-Key", "Authorization", "Traceparent"} {
		if value := request.Header.Get(header); value != "" {
			t.Errorf("the daemon got the header %s = %q", header, value)
		}
	}
}

// A gateway in front of the daemon refuses a drain without the path prefix or
// the headers of the endpoint, as it refuses any other call. Without a
// gateway, the drain goes to the root and carries no endpoint header.
func TestDeleteSandboxDrainsWithThePathPrefixAndHeadersOfTheEndpoint(t *testing.T) {
	for name, testCase := range map[string]struct {
		pathPrefix string
		headers    map[string]string
	}{
		"gateway":    {"/gateway/sandbox-1", map[string]string{"X-Gateway-Key": "gateway-key"}},
		"no gateway": {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodDelete || request.URL.Path != testCase.pathPrefix+"/" ||
					request.Header.Get("X-Gateway-Key") != testCase.headers["X-Gateway-Key"] {
					writer.WriteHeader(http.StatusBadGateway)
					return
				}
				writer.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(daemon.Close)
			rt := &headerRuntime{&fakeRuntime{daemonURL: daemon.URL + testCase.pathPrefix}, testCase.headers}

			response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 30)
			if err != nil || !response.GetDrained() {
				t.Fatalf("DeleteSandbox() = %+v, %v; want drained = true and no error", response, err)
			}
		})
	}
}

// The tasks get the full grace period. Then the runner removes the sandbox
// and says that it stopped them.
func TestDeleteSandboxRemovesWhenTheGracePeriodEnds(t *testing.T) {
	daemon := newDrainingDaemon(t)
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonURL: daemon.url}}

	start := time.Now()
	response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 1)
	if err != nil || response.GetDrained() {
		t.Fatalf("DeleteSandbox() = %+v, %v; want drained = false and no error", response, err)
	}
	if waited := time.Since(start); waited < time.Second {
		t.Fatalf("the runner waited %s, want the grace period of 1s", waited)
	}
	if got := rt.removals.Load(); got != 1 {
		t.Fatalf("removals = %d, want 1", got)
	}
}

func TestDeleteSandboxRemovesNothingWhenTheCallerLeaves(t *testing.T) {
	daemon := newDrainingDaemon(t)
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonURL: daemon.url}}
	ctx, leave := context.WithCancel(controlContext(t))

	result := startDelete(ctx, newDrainControl(rt), 30)
	daemon.awaitInProgress(t, 1)
	leave()

	got := awaitAnswer(t, result)
	if status.Code(got.err) != codes.Canceled {
		t.Fatalf("DeleteSandbox() = %+v, %v; want the error Canceled", got.response, got.err)
	}
	if removals := rt.removals.Load(); removals != 0 {
		t.Fatalf("removals = %d, want 0", removals)
	}
	daemon.awaitInProgress(t, 0)
}

func TestDeleteSandboxRemovesNothingWhenTheDaemonFails(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()

	for name, rt := range map[string]*removalRuntime{
		"daemon error":       {fakeRuntime: fakeRuntime{daemonURL: failing.URL}},
		"daemon unreachable": {fakeRuntime: fakeRuntime{daemonURL: stopped.URL}},
		"lookup error":       {fakeRuntime: fakeRuntime{daemonErr: runnerruntime.ErrSandboxNetworkUnavailable}},
	} {
		t.Run(name, func(t *testing.T) {
			response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 30)
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("DeleteSandbox() = %+v, %v; want the error Unavailable", response, err)
			}
			if got := rt.removals.Load(); got != 0 {
				t.Fatalf("removals = %d, want 0", got)
			}
		})
	}
}

func TestDeleteSandboxFollowsNoRedirectOfTheDaemon(t *testing.T) {
	var targetHits, daemonHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		daemonHits.Add(1)
		http.Redirect(writer, request, target.URL+request.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(daemon.Close)
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonURL: daemon.URL}}

	response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(rt), 30)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("DeleteSandbox() = %+v, %v; want the error Unavailable", response, err)
	}
	if daemonHits.Load() != 1 || targetHits.Load() != 0 {
		t.Fatalf("daemon hits = %d, redirect target hits = %d; want 1 and 0", daemonHits.Load(), targetHits.Load())
	}
	if got := rt.removals.Load(); got != 0 {
		t.Fatalf("removals = %d, want 0", got)
	}
}

// The limit bounds the waits only. A delete with no grace period removes the
// sandbox while the waits fill the limit.
func TestDeleteSandboxBoundsTheWaitsOfOneSandbox(t *testing.T) {
	daemon := newDrainingDaemon(t)
	rt := &removalRuntime{fakeRuntime: fakeRuntime{daemonURL: daemon.url}}
	srv := newDrainControl(rt)

	waiting := make([]<-chan deleteResult, 0, maxDrainWaitsPerSandbox)
	for range maxDrainWaitsPerSandbox {
		waiting = append(waiting, startDelete(controlContext(t), srv, 30))
	}
	daemon.awaitInProgress(t, maxDrainWaitsPerSandbox)

	response, err := deleteWithGracePeriod(controlContext(t), srv, 30)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("DeleteSandbox() over the limit = %+v, %v; want the error ResourceExhausted", response, err)
	}
	if _, err := deleteWithGracePeriod(controlContext(t), srv, 0); err != nil {
		t.Fatalf("DeleteSandbox() with no grace period failed during the waits: %v", err)
	}
	if got := rt.removals.Load(); got != 1 {
		t.Fatalf("removals during the waits = %d, want 1", got)
	}

	close(daemon.release)
	for _, result := range waiting {
		if got := awaitAnswer(t, result); got.err != nil {
			t.Fatalf("a wait under the limit failed: %v", got.err)
		}
	}
	if response, err := deleteWithGracePeriod(controlContext(t), srv, 30); err != nil || !response.GetDrained() {
		t.Fatalf("DeleteSandbox() after the waits = %+v, %v; want drained = true and no error", response, err)
	}
}

// overlappingRemovalRuntime answers as the Firecracker runtime does: while a
// removal is in progress, a second one gets ErrSandboxNotFound.
type overlappingRemovalRuntime struct {
	fakeRuntime
	inProgress atomic.Bool
	started    chan struct{} // Gets a value when a removal starts.
	results    chan error    // Gives each removal its result.
}

func (r *overlappingRemovalRuntime) DeleteSandbox(context.Context, string) error {
	if !r.inProgress.CompareAndSwap(false, true) {
		return runnerruntime.ErrSandboxNotFound
	}
	defer r.inProgress.Store(false)
	r.started <- struct{}{}
	return <-r.results
}

// A second delete must not read the "not found" of a removal in progress as
// a success: that removal can still fail and keep the sandbox.
func TestDeleteSandboxWaitsForARemovalInProgress(t *testing.T) {
	rt := &overlappingRemovalRuntime{started: make(chan struct{}, 2), results: make(chan error, 2)}
	srv := newDrainControl(rt)

	first := startDelete(controlContext(t), srv, 0)
	select {
	case <-rt.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first removal did not start")
	}
	second := startDelete(controlContext(t), srv, 0)
	expectNoAnswer(t, second, "while the first removal was in progress")

	removalFailed := errors.New("removal failed")
	rt.results <- removalFailed
	rt.results <- removalFailed
	for name, result := range map[string]<-chan deleteResult{"first": first, "second": second} {
		if got := awaitAnswer(t, result); got.err == nil {
			t.Fatalf("the %s delete answered %+v with no error, but the sandbox stays", name, got.response)
		}
	}
}
