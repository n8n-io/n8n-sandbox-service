// Test helpers: a fake runtime adapter served in process, and a fake daemon.

package remote

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	testRunnerID  = "runner-1"
	testSandboxID = "550e8400-e29b-41d4-a716-446655440000"
	testDigest    = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testImage     = "registry.example/n8n-sandbox@" + testDigest
)

// fakeAdapter keeps sandboxes in memory and records its creates and deletes.
type fakeAdapter struct {
	pb.UnimplementedRemoteRuntimeServer

	mutex         sync.Mutex
	info          *pb.GetInfoResponse
	daemonBaseURL string
	daemonHeaders map[string]string
	labelsByID    map[string]map[string]string
	creates       []*pb.CreateSandboxRequest
	deletes       []string
	// createErrors are returned one each by the next creates, before one works.
	createErrors []error
	// deleteErrors are returned one each by the next deletes, before one works.
	deleteErrors []error
	// ignoreLabelFilter makes ListSandboxes return every sandbox.
	ignoreLabelFilter bool
	// storedDigests are the volumes the adapter has. A create for another one is
	// refused with VOLUMES_MISSING.
	storedDigests map[string]struct{}
	// attachedAnswer is the volumes_attached of a create when set. Otherwise it
	// says that every volume of the request is attached.
	attachedAnswer []bool

	stateByID map[string]pb.SandboxState
	// getSandboxError is returned by GetSandbox when set.
	getSandboxError error
	// deleteDelay makes each delete slow. activeDeletes and maxActiveDeletes count
	// the deletes at one time.
	deleteDelay                     time.Duration
	activeDeletes, maxActiveDeletes int
	// deleteReached and deleteRelease hold DeleteSandbox like the stop pair does.
	deleteReached chan struct{}
	deleteRelease chan struct{}

	// stopError is returned by StopSandbox when set, without stopping.
	stopError error
	// stopReached and stopRelease hold StopSandbox when set: it signals stopReached,
	// then waits for stopRelease to close, and only then stops.
	stopReached chan struct{}
	stopRelease chan struct{}
	// startError is returned by StartSandbox when set, without starting.
	startError error
	// startReached and startRelease hold StartSandbox like the stop pair does.
	startReached chan struct{}
	startRelease chan struct{}
	kept         pb.StopKeeps // what StartSandbox reports
	startsCount  int
	callsCount   int // all calls, of any method
}

func newFakeAdapter(daemonBaseURL string) *fakeAdapter {
	return &fakeAdapter{
		info:          &pb.GetInfoResponse{ProtocolVersion: 1, StopKeeps: pb.StopKeeps_STOP_KEEPS_NOTHING},
		daemonBaseURL: daemonBaseURL,
		labelsByID:    map[string]map[string]string{},
		stateByID:     map[string]pb.SandboxState{},
		storedDigests: map[string]struct{}{},
	}
}

// mountVolumes makes the adapter report mounts_volumes. Call it before Prepare.
func (adapter *fakeAdapter) mountVolumes() {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	adapter.info.MountsVolumes = true
}

func (adapter *fakeAdapter) storeVolumes(digests ...string) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	for _, digest := range digests {
		adapter.storedDigests[digest] = struct{}{}
	}
}

func (adapter *fakeAdapter) GetInfo(context.Context, *pb.GetInfoRequest) (*pb.GetInfoResponse, error) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	return adapter.info, nil
}

func (adapter *fakeAdapter) CreateSandbox(_ context.Context, request *pb.CreateSandboxRequest) (*pb.CreateSandboxResponse, error) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	adapter.creates = append(adapter.creates, request)
	if len(adapter.createErrors) > 0 {
		err := adapter.createErrors[0]
		adapter.createErrors = adapter.createErrors[1:]
		return nil, err
	}
	var missingDigests []string
	for _, mount := range request.GetVolumes() {
		if _, stored := adapter.storedDigests[mount.GetSha256()]; !stored {
			missingDigests = append(missingDigests, mount.GetSha256())
		}
	}
	if len(missingDigests) > 0 {
		return nil, volumesMissingRefusal(missingDigests...)
	}
	attached := slices.Repeat([]bool{true}, len(request.GetVolumes()))
	if adapter.attachedAnswer != nil {
		attached = adapter.attachedAnswer
	}
	adapter.labelsByID[request.GetSandboxId()] = request.GetLabels()
	adapter.stateByID[request.GetSandboxId()] = pb.SandboxState_SANDBOX_STATE_RUNNING
	return &pb.CreateSandboxResponse{DaemonEndpoint: adapter.endpoint(), VolumesAttached: attached}, nil
}

func (adapter *fakeAdapter) DeleteSandbox(_ context.Context, request *pb.DeleteSandboxRequest) (*pb.DeleteSandboxResponse, error) {
	adapter.mutex.Lock()
	adapter.activeDeletes++
	adapter.maxActiveDeletes = max(adapter.maxActiveDeletes, adapter.activeDeletes)
	delay := adapter.deleteDelay
	reached, release := adapter.deleteReached, adapter.deleteRelease
	adapter.mutex.Unlock()
	if release != nil {
		reached <- struct{}{}
		<-release
	}
	time.Sleep(delay)
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	adapter.activeDeletes--
	adapter.deletes = append(adapter.deletes, request.GetSandboxId())
	if len(adapter.deleteErrors) > 0 {
		err := adapter.deleteErrors[0]
		adapter.deleteErrors = adapter.deleteErrors[1:]
		return nil, err
	}
	delete(adapter.labelsByID, request.GetSandboxId())
	delete(adapter.stateByID, request.GetSandboxId())
	return &pb.DeleteSandboxResponse{}, nil
}

func (adapter *fakeAdapter) endpoint() *pb.DaemonEndpoint {
	return &pb.DaemonEndpoint{BaseUrl: adapter.daemonBaseURL, Headers: adapter.daemonHeaders}
}

func (adapter *fakeAdapter) GetSandbox(_ context.Context, request *pb.GetSandboxRequest) (*pb.GetSandboxResponse, error) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	if adapter.getSandboxError != nil {
		return nil, adapter.getSandboxError
	}
	state, found := adapter.stateByID[request.GetSandboxId()]
	if !found {
		return &pb.GetSandboxResponse{State: pb.SandboxState_SANDBOX_STATE_GONE}, nil
	}
	return &pb.GetSandboxResponse{State: state, DaemonEndpoint: adapter.endpoint()}, nil
}

func (adapter *fakeAdapter) StopSandbox(_ context.Context, request *pb.StopSandboxRequest) (*pb.StopSandboxResponse, error) {
	adapter.mutex.Lock()
	reached, release := adapter.stopReached, adapter.stopRelease
	adapter.mutex.Unlock()
	if release != nil {
		reached <- struct{}{}
		<-release
	}
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	if adapter.stopError != nil {
		return nil, adapter.stopError
	}
	adapter.stateByID[request.GetSandboxId()] = pb.SandboxState_SANDBOX_STATE_STOPPED
	return &pb.StopSandboxResponse{}, nil
}

func (adapter *fakeAdapter) StartSandbox(_ context.Context, request *pb.StartSandboxRequest) (*pb.StartSandboxResponse, error) {
	adapter.mutex.Lock()
	adapter.startsCount++
	reached, release := adapter.startReached, adapter.startRelease
	adapter.mutex.Unlock()
	if release != nil {
		reached <- struct{}{}
		<-release
	}
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	if adapter.startError != nil {
		return nil, adapter.startError
	}
	adapter.stateByID[request.GetSandboxId()] = pb.SandboxState_SANDBOX_STATE_RUNNING
	return &pb.StartSandboxResponse{DaemonEndpoint: adapter.endpoint(), Kept: adapter.kept}, nil
}

func (adapter *fakeAdapter) ListSandboxes(_ context.Context, request *pb.ListSandboxesRequest) (*pb.ListSandboxesResponse, error) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	response := &pb.ListSandboxesResponse{}
	for sandboxID, labels := range adapter.labelsByID {
		if adapter.ignoreLabelFilter || labels[runnerIDLabel] == request.GetLabels()[runnerIDLabel] {
			response.Sandboxes = append(response.Sandboxes, &pb.SandboxSummary{SandboxId: sandboxID, Labels: labels})
		}
	}
	return response, nil
}

func (adapter *fakeAdapter) countCall(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	adapter.mutex.Lock()
	adapter.callsCount++
	adapter.mutex.Unlock()
	return handler(ctx, request)
}

func (adapter *fakeAdapter) callCount() int {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	return adapter.callsCount
}

func (adapter *fakeAdapter) startCount() int {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	return adapter.startsCount
}

func (adapter *fakeAdapter) seen() (creates []*pb.CreateSandboxRequest, deletes []string) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	return adapter.creates, adapter.deletes
}

func (adapter *fakeAdapter) has(sandboxID string) bool {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	_, found := adapter.labelsByID[sandboxID]
	return found
}

func capacityRefusal() error {
	refusal, _ := status.New(codes.ResourceExhausted, "").WithDetails(&errdetails.ErrorInfo{Domain: adapterErrorDomain, Reason: capacityExhaustedCause})
	return refusal.Err()
}

func volumesMissingRefusal(digests ...string) error {
	refusal, _ := status.New(codes.FailedPrecondition, "").WithDetails(&errdetails.ErrorInfo{
		Domain:   adapterErrorDomain,
		Reason:   volumesMissingCause,
		Metadata: map[string]string{missingVolumesKey: strings.Join(digests, ",")},
	})
	return refusal.Err()
}

// startFakeDaemon answers every path with healthStatus and records the headers and paths of the requests.
func startFakeDaemon(t *testing.T, healthStatus int) (server *httptest.Server, requestHeaders func() []http.Header, requestPaths func() []string) {
	t.Helper()
	var mutex sync.Mutex
	var seen []http.Header
	var seenPaths []string
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		seen = append(seen, request.Header.Clone())
		seenPaths = append(seenPaths, request.URL.Path)
		mutex.Unlock()
		writer.WriteHeader(healthStatus)
	}))
	t.Cleanup(server.Close)
	return server, func() []http.Header {
			mutex.Lock()
			defer mutex.Unlock()
			return append([]http.Header(nil), seen...)
		}, func() []string {
			mutex.Lock()
			defer mutex.Unlock()
			return append([]string(nil), seenPaths...)
		}
}

// newTestRuntime connects a runtime to adapter in process. It is not prepared.
func newTestRuntime(t *testing.T, adapter *fakeAdapter) *Runtime {
	t.Helper()
	listener := bufconn.Listen(1 << 20) // 1 MiB buffer
	server := grpc.NewServer(grpc.UnaryInterceptor(adapter.countCall))
	pb.RegisterRemoteRuntimeServer(server, adapter)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	connection, err := grpc.NewClient("passthrough:///adapter",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	runtime := newRuntime(pb.NewRemoteRuntimeClient(connection), &config.Config{RunnerID: testRunnerID, CapacityTotal: 7}, Config{SandboxImage: testImage, DefaultMemoryMB: 256, DefaultCPUPercent: 150, DefaultPidsMax: 99}, runnerruntime.NoProxyTransport)
	runtime.retryDelay = time.Millisecond
	return runtime
}

func prepareTestRuntime(t *testing.T, adapter *fakeAdapter) *Runtime {
	t.Helper()
	runtime := newTestRuntime(t, adapter)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runtime.Prepare(ctx)
	select {
	case <-runtime.ReadyCh():
	default:
		t.Fatal("runtime is not ready after Prepare")
	}
	return runtime
}
