package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

var (
	generalKind     = sandboxkind.Set{sandboxkind.General: {}}
	codeKind        = sandboxkind.Set{sandboxkind.Code: {}}
	generalCodeKind = sandboxkind.Set{sandboxkind.General: {}, sandboxkind.Code: {}}
)

func codeRuntime(t *testing.T, kinds sandboxkind.Set) (*Runtime, *fakeDockerBackend, *[]string) {
	t.Helper()
	events := []string{}
	backend := &fakeDockerBackend{events: &events, containerID: "container-1", ip: "172.19.0.2"}
	runnerConfig := &config.Config{SandboxKinds: kinds, CodeCPUPercent: 50, CodeMaxMemoryMB: 2048}
	runtime := newRuntime(runnerConfig, Config{SandboxImage: "sandbox-image", CodeImage: "code-image", DefaultMemoryMB: 512, DefaultCPUPercent: 100, DefaultPidsMax: 256}, backend)
	runtime.imagesReady.Store(true)
	runtime.applyPolicy = func(string, string, string, string, int, bool) error { return nil }
	runtime.teardownRules = func(string) error { return nil }
	runtime.waitForDaemon = func(context.Context, string) error {
		events = append(events, "waitForDaemon")
		return nil
	}
	runtime.waitForCodeDaemon = func(context.Context, string) error {
		events = append(events, "waitForCodeDaemon")
		return nil
	}
	return runtime, backend, &events
}

func codeOptions() *runnerruntime.CreateOptions {
	return &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone, CodeOpts: &runnerruntime.CodeOptions{MemoryMB: 768}}
}

func TestCreateCodeSandboxUsesCodeImageAndLimits(t *testing.T) {
	runtime, backend, events := codeRuntime(t, codeKind)

	if _, err := runtime.CreateSandbox(context.Background(), "sandbox-id-1234", codeOptions()); err != nil {
		t.Fatalf("CreateSandbox() failed: %v", err)
	}
	if backend.image != "code-image" || backend.kind != sandboxkind.Code {
		t.Fatalf("created image = %q, kind = %q, want code-image, code", backend.image, backend.kind)
	}
	want := ResourceLimits{MemoryMB: 768, CPUPercent: 50, PidsMax: 256}
	if *backend.limits != want {
		t.Fatalf("limits = %+v, want %+v", *backend.limits, want)
	}
	if backend.network != runnerNoEgressNetwork {
		t.Fatalf("network = %q, want %q", backend.network, runnerNoEgressNetwork)
	}
	if _, err := runtime.ensureSandboxRunningOnce(context.Background(), "sandbox-id-1234"); err != nil {
		t.Fatalf("ensureSandboxRunningOnce() failed: %v", err)
	}
	var waits []string
	for _, event := range *events {
		if event == "waitForDaemon" || event == "waitForCodeDaemon" {
			waits = append(waits, event)
		}
	}
	if want := []string{"waitForCodeDaemon", "waitForCodeDaemon"}; !reflect.DeepEqual(waits, want) {
		t.Fatalf("readiness checks = %v, want %v", waits, want)
	}
}

func TestCreateGeneralSandboxIgnoresCodeSettings(t *testing.T) {
	runtime, backend, _ := codeRuntime(t, generalCodeKind)

	if _, err := runtime.CreateSandbox(context.Background(), "sandbox-id-1234", nil); err != nil {
		t.Fatalf("CreateSandbox() failed: %v", err)
	}
	want := ResourceLimits{MemoryMB: 512, CPUPercent: 100, PidsMax: 256}
	if backend.image != "sandbox-image" || backend.kind != sandboxkind.General || *backend.limits != want {
		t.Fatalf("created image = %q, kind = %q, limits = %+v; want sandbox-image, general, %+v", backend.image, backend.kind, *backend.limits, want)
	}
}

func TestCreateCodeSandboxRefusedBeforeCreate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kinds       sandboxkind.Set
		options     *runnerruntime.CreateOptions
		imagesReady bool
		want        error
	}{
		{"code disabled", generalKind, codeOptions(), true, runnerruntime.ErrCodeSandboxesUnsupported},
		{"general disabled", codeKind, nil, true, runnerruntime.ErrGeneralSandboxesUnsupported},
		{"images not ready", codeKind, codeOptions(), false, errImagesNotReady},
		{"code disabled, images not ready", generalKind, codeOptions(), false, runnerruntime.ErrCodeSandboxesUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, backend, _ := codeRuntime(t, tc.kinds)
			runtime.imagesReady.Store(tc.imagesReady)

			if _, err := runtime.CreateSandbox(context.Background(), "sandbox-id-1234", tc.options); !errors.Is(err, tc.want) {
				t.Fatalf("CreateSandbox() error = %v, want %v", err, tc.want)
			}
			if backend.isCreated() {
				t.Fatal("a container was created")
			}
		})
	}
}

func TestCheckImagesRequiresOnlyTheImagesOfTheEnabledKinds(t *testing.T) {
	const sandboxImageVar, codeImageVar = "SANDBOX_RUNNER_DOCKER_SANDBOX_IMAGE", "SANDBOX_RUNNER_DOCKER_CODE_IMAGE"
	for _, tc := range []struct {
		name    string
		kinds   sandboxkind.Set
		cfg     Config
		wantErr string
	}{
		{"general without sandbox image", generalKind, Config{CodeImage: "code-image"}, sandboxImageVar},
		{"general without code image", generalKind, Config{SandboxImage: "sandbox-image"}, ""},
		{"code without code image", codeKind, Config{SandboxImage: "sandbox-image"}, codeImageVar},
		{"code without sandbox image", codeKind, Config{CodeImage: "code-image"}, ""},
		{"both without sandbox image", generalCodeKind, Config{CodeImage: "code-image"}, sandboxImageVar},
		{"both without code image", generalCodeKind, Config{SandboxImage: "sandbox-image"}, codeImageVar},
		{"both with both images", generalCodeKind, Config{SandboxImage: "sandbox-image", CodeImage: "code-image"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkImages(tc.kinds, tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkImages() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkImages() = %v, want an error about %s", err, tc.wantErr)
			}
		})
	}
}

func TestNewChecksImagesBeforeDocker(t *testing.T) {
	_, err := New(&config.Config{SandboxKinds: codeKind}, Config{SandboxImage: "sandbox-image"})
	if err == nil || !strings.Contains(err.Error(), "SANDBOX_RUNNER_DOCKER_CODE_IMAGE") {
		t.Fatalf("New() = %v, want an error about SANDBOX_RUNNER_DOCKER_CODE_IMAGE", err)
	}
}

func TestDockerContainerCreateArgsLabelTheKind(t *testing.T) {
	for _, kind := range []sandboxkind.Kind{sandboxkind.General, sandboxkind.Code} {
		args := dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "image", network: runnerBridgeNetwork, kind: kind}, nil, false)
		if label := containerLabelKind + "=" + string(kind); !slices.Contains(args, label) {
			t.Fatalf("%s sandbox args %v do not have the label %s", kind, args, label)
		}
	}
}

func TestDockerContainerCreateArgsSetTheLanesOfACodeSandbox(t *testing.T) {
	const lanes = "CODE_DAEMON_MAX_CONCURRENCY=1"
	for kind, want := range map[sandboxkind.Kind]bool{sandboxkind.General: false, sandboxkind.Code: true} {
		args := dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "image", network: runnerBridgeNetwork, kind: kind}, nil, false)
		if got := slices.Contains(args, lanes); got != want {
			t.Fatalf("%s sandbox args %v have %s: %t, want %t", kind, args, lanes, got, want)
		}
	}
}

// A container from before the kind label is general.
func TestKindOf(t *testing.T) {
	for _, tc := range []struct {
		labels map[string]string
		want   sandboxkind.Kind
	}{
		{nil, sandboxkind.General},
		{map[string]string{containerLabelKind: "general"}, sandboxkind.General},
		{map[string]string{containerLabelKind: "code"}, sandboxkind.Code},
		{map[string]string{containerLabelKind: "unknown"}, sandboxkind.General},
	} {
		inspect := &containerInspect{}
		inspect.Config.Labels = tc.labels
		if got := kindOf(inspect); got != tc.want {
			t.Errorf("kindOf(%v) = %q, want %q", tc.labels, got, tc.want)
		}
	}
}

// pullRecorder records the images pulled and never sees a container death. A
// pull of an image in blocked waits until its context ends.
type pullRecorder struct {
	*fakeDockerBackend
	mu      sync.Mutex
	pulled  []string
	blocked map[string]bool
}

func (p *pullRecorder) pullImage(ctx context.Context, image string) error {
	p.mu.Lock()
	p.pulled = append(p.pulled, image)
	blocked := p.blocked[image]
	p.mu.Unlock()
	if blocked {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (p *pullRecorder) watchContainerDeaths(ctx context.Context, _ func(string, string)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (p *pullRecorder) ping(context.Context) error { return nil }

func (p *pullRecorder) images() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pulled)
}

func TestPreparePullsTheImagesOfTheEnabledKinds(t *testing.T) {
	for _, tc := range []struct {
		kinds sandboxkind.Set
		want  []string
	}{
		{generalKind, []string{"sandbox-image"}},
		{codeKind, []string{"code-image"}},
		{generalCodeKind, []string{"code-image", "sandbox-image"}},
	} {
		backend := &pullRecorder{fakeDockerBackend: &fakeDockerBackend{events: &[]string{}}}
		runtime := newRuntime(&config.Config{SandboxKinds: tc.kinds}, Config{SandboxImage: "sandbox-image", CodeImage: "code-image"}, backend)
		ctx, cancel := context.WithCancel(context.Background())
		runtime.Prepare(ctx)
		cancel()

		got := backend.images()
		slices.Sort(got)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("kinds = %s: pulled %v, want %v", tc.kinds, got, tc.want)
		}
		if err := runtime.Ready(context.Background()); err != nil {
			t.Fatalf("kinds = %s: Ready() = %v", tc.kinds, err)
		}
		select {
		case <-runtime.ReadyCh():
		default:
			t.Fatalf("kinds = %s: ReadyCh() is not closed", tc.kinds)
		}
	}
}

// The runner is not ready while one of its images is not pulled, so it does
// not advertise a kind of sandbox that it cannot start.
func TestReadyWaitsForEveryImage(t *testing.T) {
	for _, blocked := range []string{"sandbox-image", "code-image"} {
		backend := &pullRecorder{fakeDockerBackend: &fakeDockerBackend{events: &[]string{}}, blocked: map[string]bool{blocked: true}}
		runtime := newRuntime(&config.Config{SandboxKinds: generalCodeKind}, Config{SandboxImage: "sandbox-image", CodeImage: "code-image"}, backend)
		ctx, cancel := context.WithCancel(context.Background())
		prepared := make(chan struct{})
		go func() {
			runtime.Prepare(ctx)
			close(prepared)
		}()

		select {
		case <-prepared:
			t.Fatalf("blocked %s: Prepare() returned before every pull finished", blocked)
		case <-time.After(50 * time.Millisecond):
		}
		if err := runtime.Ready(context.Background()); !errors.Is(err, errImagesNotReady) {
			t.Fatalf("blocked %s: Ready() = %v, want %v", blocked, err, errImagesNotReady)
		}
		cancel()
		<-prepared
		if err := runtime.Ready(context.Background()); !errors.Is(err, errImagesNotReady) {
			t.Fatalf("blocked %s: Ready() after a canceled pull = %v, want %v", blocked, err, errImagesNotReady)
		}
	}
}

func TestWaitForCodeDaemonChecksHealthOnly(t *testing.T) {
	var paths []string
	var mu sync.Mutex
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		paths = append(paths, request.URL.Path)
		mu.Unlock()
		if request.URL.Path != "/healthz" {
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer daemon.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForCodeDaemon(ctx, daemon.URL); err != nil {
		t.Fatalf("waitForCodeDaemon() failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(paths, []string{"/healthz"}) {
		t.Fatalf("requests = %v, want one /healthz", paths)
	}
}
