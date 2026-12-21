package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/netpolicy"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

func TestCreateSandboxSendsTheContractAndChecksTheDaemon(t *testing.T) {
	daemon, daemonRequests, daemonPaths := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL + "/gateway/")
	adapter.daemonHeaders = map[string]string{"X-Gateway-Key": "gateway-key", "Authorization": "Bearer gateway-token"}
	runtime := prepareTestRuntime(t, adapter)

	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil); err != nil {
		t.Fatal(err)
	}
	creates, _ := adapter.seen()
	request := creates[0]
	if request.GetKind() != pb.SandboxKind_SANDBOX_KIND_WORKSPACE || request.GetImage().GetDigest() != testDigest ||
		request.GetImage().GetReference() != "registry.example/n8n-sandbox" || request.GetLabels()[runnerIDLabel] != testRunnerID {
		t.Errorf("request = %v", request)
	}
	if got := request.GetResources(); got.GetMemoryBytes() != 256<<20 || got.GetCpuPercent() != 150 || got.GetPidsLimit() != 99 {
		t.Errorf("resources = %v", got)
	}
	if request.GetEgress() != pb.Egress_EGRESS_PUBLIC || !slices.Equal(request.GetBlockedCidrs(), netpolicy.PrivateRangesV4) {
		t.Errorf("egress = %v, blocked = %v", request.GetEgress(), request.GetBlockedCidrs())
	}

	if url, _ := runtime.DaemonURL(context.Background(), testSandboxID); url != daemon.URL+"/gateway" {
		t.Errorf("DaemonURL = %q", url)
	}
	if health := daemonRequests(); len(health) == 0 || health[0].Get("Authorization") != "Bearer gateway-token" || health[0].Get("X-Gateway-Key") != "gateway-key" {
		t.Errorf("health check headers = %v", health)
	}
	if paths := daemonPaths(); len(paths) == 0 || paths[0] != "/gateway/healthz" {
		t.Errorf("health check paths = %v, want /gateway/healthz first", paths)
	}

	// With stop_keeps NOTHING, a stop deletes, and the sandbox is gone for the next request.
	if err := runtime.StopSandbox(context.Background(), testSandboxID); err != nil || adapter.has(testSandboxID) {
		t.Fatalf("StopSandbox: %v; sandbox on the adapter: %v", err, adapter.has(testSandboxID))
	}
	if _, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("EnsureSandboxRunning error = %v, want not found", err)
	}
}

func TestCreateSandboxFailures(t *testing.T) {
	cases := []struct {
		name         string
		createErrors []error
		healthStatus int
		wantCreates  int
		wantDeletes  int
		wantFailure  bool
		wantErr      error // when set, the failure wraps it
	}{
		{"repeats unavailable and deadline exceeded", []error{status.Error(codes.Unavailable, ""), status.Error(codes.DeadlineExceeded, "")}, 200, 3, 0, false, nil},
		{"capacity refusal creates nothing", []error{capacityRefusal()}, 200, 1, 0, true, runnerruntime.ErrCapacityExhausted},
		{"other codes are final and deleted", []error{status.Error(codes.Internal, "")}, 200, 1, 1, true, nil},
		{"daemon answers 401 to the endpoint's headers", nil, http.StatusUnauthorized, 1, 1, true, errEndpointHeadersWrong},
		{"daemon answers 403 to the endpoint's headers", nil, http.StatusForbidden, 1, 1, true, errEndpointHeadersWrong},
		{"daemon redirects the health check", nil, http.StatusFound, 1, 1, true, errEndpointRedirects},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			daemon, _, _ := startFakeDaemon(t, testCase.healthStatus)
			adapter := newFakeAdapter(daemon.URL)
			runtime := prepareTestRuntime(t, adapter)
			adapter.createErrors = testCase.createErrors

			_, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil)
			if (err != nil) != testCase.wantFailure || (testCase.wantErr != nil && !errors.Is(err, testCase.wantErr)) {
				t.Errorf("error = %v, want failure %v wrapping %v", err, testCase.wantFailure, testCase.wantErr)
			}
			if creates, deletes := adapter.seen(); len(creates) != testCase.wantCreates || len(deletes) != testCase.wantDeletes {
				t.Errorf("creates = %d, deletes = %d; want %d, %d", len(creates), len(deletes), testCase.wantCreates, testCase.wantDeletes)
			}
		})
	}

	t.Run("budget runs out", func(t *testing.T) {
		adapter := newFakeAdapter("http://unused.invalid")
		runtime := prepareTestRuntime(t, adapter)
		for range 1000 {
			adapter.createErrors = append(adapter.createErrors, status.Error(codes.Unavailable, ""))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond) // stands for CreateBudget
		defer cancel()
		if _, err := runtime.CreateSandbox(ctx, testSandboxID, nil); err == nil {
			t.Fatal("CreateSandbox succeeded")
		}
		if _, deletes := adapter.seen(); len(deletes) != 1 {
			t.Errorf("deletes = %v, want one, made after the budget ran out", deletes)
		}
	})
}

func TestCreateSandboxRefusesWhatIsNotSupportedYet(t *testing.T) {
	daemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL)
	runtime := prepareTestRuntime(t, adapter)

	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, &runnerruntime.CreateOptions{CodeOpts: &runnerruntime.CodeOptions{}}); !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
		t.Errorf("code sandbox: %v", err)
	}
	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, &runnerruntime.CreateOptions{Volumes: runnerruntime.Volumes{{Optional: false}}}); !errors.Is(err, runnerruntime.ErrVolumesUnsupported) {
		t.Errorf("required volume: %v", err)
	}
	info, err := runtime.CreateSandbox(context.Background(), testSandboxID, &runnerruntime.CreateOptions{Volumes: runnerruntime.Volumes{{Optional: true}}})
	if err != nil || len(info.VolumesLeftOut) != 1 {
		t.Errorf("optional volume: %v, %v", info, err)
	}
	if creates, _ := adapter.seen(); len(creates) != 1 || len(creates[0].GetVolumes()) != 0 {
		t.Errorf("creates = %v, want one without volumes", creates)
	}
}

func TestParseEndpointRefusesWhatAnEndpointMustNotSet(t *testing.T) {
	for name, endpoint := range map[string]*pb.DaemonEndpoint{
		"credentials in the URL": {BaseUrl: "https://user:pass@daemon.example"},
		"query":                  {BaseUrl: "https://daemon.example/?a=b"},
		"Host header":            {BaseUrl: "https://daemon.example", Headers: map[string]string{"host": "other.example"}},
		"hop-by-hop header":      {BaseUrl: "https://daemon.example", Headers: map[string]string{"Transfer-Encoding": "chunked"}},
		"Proxy- header":          {BaseUrl: "https://daemon.example", Headers: map[string]string{"proxy-token": "secret"}},
		"invalid header name":    {BaseUrl: "https://daemon.example", Headers: map[string]string{"X Gateway": "x"}},
		"invalid header value":   {BaseUrl: "https://daemon.example", Headers: map[string]string{"X-Gateway": "a\r\nb: c"}},
		"duplicate header name":  {BaseUrl: "https://daemon.example", Headers: map[string]string{"X-Gateway": "a", "x-gateway": "b"}},
	} {
		if _, err := parseEndpoint(endpoint); err == nil {
			t.Errorf("%s: parseEndpoint succeeded", name)
		}
	}
}

func TestPrepareCleansUpOwnSandboxesAndRefusesAnUnusableAdapter(t *testing.T) {
	// The adapter ignores the label filter, so the runner must not trust it.
	adapter := newFakeAdapter("http://unused.invalid")
	adapter.ignoreLabelFilter = true
	adapter.labelsByID["mine"] = map[string]string{runnerIDLabel: testRunnerID}
	adapter.labelsByID["other"] = map[string]string{runnerIDLabel: "runner-2"}
	runtime := prepareTestRuntime(t, adapter)
	if adapter.has("mine") || !adapter.has("other") {
		t.Error("the runner must delete its own sandboxes and no others")
	}
	adapter.labelsByID["mine-again"] = map[string]string{runnerIDLabel: testRunnerID}
	if capacity, err := runtime.Capacity(context.Background()); err != nil || capacity.Used != 1 || capacity.Total != 7 {
		t.Errorf("capacity = %+v, %v; want 1 of the runner's own 7", capacity, err)
	}

	for name, info := range map[string]*pb.GetInfoResponse{
		"protocol version 2": {ProtocolVersion: 2, StopKeeps: pb.StopKeeps_STOP_KEEPS_FILES},
		"no stop_keeps":      {ProtocolVersion: 1},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := newFakeAdapter("http://unused.invalid")
			adapter.info = info
			adapter.labelsByID["old"] = map[string]string{runnerIDLabel: testRunnerID}
			runtime := newTestRuntime(t, adapter)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			runtime.Prepare(ctx)
			if runtime.Ready(context.Background()) == nil || !adapter.has("old") {
				t.Error("the runtime is ready, or deleted a sandbox, before it accepted the adapter")
			}
		})
	}
}

func TestPrepareDeletesManySandboxesAtOnceWithinALimit(t *testing.T) {
	const sandboxCount = 40
	adapter := newFakeAdapter("http://unused.invalid")
	adapter.deleteDelay = 20 * time.Millisecond
	for index := range sandboxCount {
		adapter.labelsByID[fmt.Sprintf("old-%d", index)] = map[string]string{runnerIDLabel: testRunnerID}
	}
	prepareTestRuntime(t, adapter)

	if _, deletes := adapter.seen(); len(deletes) != sandboxCount {
		t.Errorf("deletes = %d, want %d", len(deletes), sandboxCount)
	}
	if adapter.maxActiveDeletes < 2 || adapter.maxActiveDeletes > deleteConcurrency {
		t.Errorf("most deletes at once = %d, want 2 to %d", adapter.maxActiveDeletes, deleteConcurrency)
	}
}

func TestGetSandboxInfoForgetsASandboxTheAdapterLost(t *testing.T) {
	cases := []struct {
		name        string
		lose        func(*fakeAdapter)
		wantGone    bool
		wantFailure bool
	}{
		{"running", func(*fakeAdapter) {}, false, false},
		{"GONE", func(adapter *fakeAdapter) { delete(adapter.stateByID, testSandboxID) }, true, true},
		{"NOT_FOUND", func(adapter *fakeAdapter) { adapter.getSandboxError = status.Error(codes.NotFound, "") }, true, true},
		{"adapter error", func(adapter *fakeAdapter) { adapter.getSandboxError = status.Error(codes.Internal, "") }, false, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			daemon, _, _ := startFakeDaemon(t, http.StatusOK)
			adapter := newFakeAdapter(daemon.URL)
			runtime := prepareTestRuntime(t, adapter)
			if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, nil); err != nil {
				t.Fatal(err)
			}
			adapter.mutex.Lock()
			testCase.lose(adapter)
			adapter.mutex.Unlock()

			_, err := runtime.GetSandboxInfo(context.Background(), testSandboxID)
			if (err != nil) != testCase.wantFailure || errors.Is(err, runnerruntime.ErrSandboxNotFound) != testCase.wantGone {
				t.Errorf("error = %v, want failure %v, gone %v", err, testCase.wantFailure, testCase.wantGone)
			}
			if _, found := runtime.lookup(testSandboxID); found == testCase.wantGone {
				t.Errorf("runner has the sandbox = %v, want %v", found, !testCase.wantGone)
			}
		})
	}
}

func TestBifrostUnavailable(t *testing.T) {
	opts := &runnerruntime.CreateOptions{Egress: runnerruntime.EgressBifrost}
	if _, err := new(Runtime).CreateSandbox(t.Context(), "sandbox-id-1234", opts); !errors.Is(err, runnerruntime.ErrBifrostUnsupported) {
		t.Fatalf("bifrost: %v", err)
	}
}
