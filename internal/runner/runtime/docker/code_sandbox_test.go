package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

func codeRuntime(t *testing.T, enabled bool) (*Runtime, *fakeDockerBackend, *[]string) {
	t.Helper()
	events := []string{}
	backend := &fakeDockerBackend{events: &events, containerID: "container-1", ip: "172.19.0.2"}
	runnerConfig := &config.Config{CodeSandboxesEnabled: enabled, CodeCPUPercent: 50, CodeMaxMemoryMB: 2048}
	m := newRuntime(runnerConfig, Config{SandboxImage: "sandbox-image", CodeImage: "code-image", DefaultMemoryMB: 512, DefaultCPUPercent: 100, DefaultPidsMax: 256}, backend)
	m.imagesReady.Store(true)
	m.applyPolicy = func(string, string, string, string, int, bool) error { return nil }
	m.teardownRules = func(string) error { return nil }
	m.generalSandboxes.waitForDaemon = func(context.Context, string) error {
		events = append(events, "waitForDaemon")
		return nil
	}
	if enabled {
		m.codeSandboxes.waitForCodeDaemon = func(context.Context, string) error {
			events = append(events, "waitForCodeDaemon")
			return nil
		}
	} else if m.codeSandboxes != nil {
		t.Fatal("code sandboxes are disabled, but the runtime has a code profile")
	}
	return m, backend, &events
}

func codeOptions() *runnerruntime.CreateOptions {
	return &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone, CodeOpts: &runnerruntime.CodeOptions{MemoryMB: 768}}
}

func TestCreateCodeSandboxUsesCodeImageAndLimits(t *testing.T) {
	m, backend, events := codeRuntime(t, true)

	if _, err := m.CreateSandbox(context.Background(), "sandbox-id-1234", codeOptions()); err != nil {
		t.Fatalf("CreateSandbox() failed: %v", err)
	}
	if backend.image != "code-image" || backend.kind != sandboxKindCode {
		t.Fatalf("created image = %q, kind = %q, want code-image, code", backend.image, backend.kind)
	}
	want := ResourceLimits{MemoryMB: 768, CPUPercent: 50, PidsMax: 256}
	if *backend.limits != want {
		t.Fatalf("limits = %+v, want %+v", *backend.limits, want)
	}
	if backend.network != runnerNoEgressNetwork {
		t.Fatalf("network = %q, want %q", backend.network, runnerNoEgressNetwork)
	}
	if _, err := m.ensureSandboxRunningOnce(context.Background(), "sandbox-id-1234"); err != nil {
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
	m, backend, _ := codeRuntime(t, true)

	if _, err := m.CreateSandbox(context.Background(), "sandbox-id-1234", nil); err != nil {
		t.Fatalf("CreateSandbox() failed: %v", err)
	}
	want := ResourceLimits{MemoryMB: 512, CPUPercent: 100, PidsMax: 256}
	if backend.image != "sandbox-image" || backend.kind != sandboxKindGeneral || *backend.limits != want {
		t.Fatalf("created image = %q, kind = %q, limits = %+v; want sandbox-image, general, %+v", backend.image, backend.kind, *backend.limits, want)
	}
}

func TestCreateCodeSandboxRefusedBeforeCreate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     bool
		imagesReady bool
		want        error
	}{
		{"disabled", false, true, runnerruntime.ErrCodeSandboxesUnsupported},
		{"images not ready", true, false, errImagesNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, backend, _ := codeRuntime(t, tc.enabled)
			m.imagesReady.Store(tc.imagesReady)

			if _, err := m.CreateSandbox(context.Background(), "sandbox-id-1234", codeOptions()); !errors.Is(err, tc.want) {
				t.Fatalf("CreateSandbox() error = %v, want %v", err, tc.want)
			}
			if backend.isCreated() {
				t.Fatal("a container was created")
			}
		})
	}
}

func TestNewRequiresCodeImageWhenEnabled(t *testing.T) {
	_, err := New(&config.Config{CodeSandboxesEnabled: true}, Config{SandboxImage: "sandbox-image"})
	if err == nil {
		t.Fatal("New() succeeded without a code image")
	}
}

func TestDockerContainerCreateArgsLabelTheKind(t *testing.T) {
	for _, kind := range []sandboxKind{sandboxKindGeneral, sandboxKindCode} {
		args := dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "image", network: runnerBridgeNetwork, kind: kind}, nil, false)
		if label := containerLabelKind + "=" + string(kind); !slices.Contains(args, label) {
			t.Fatalf("%s sandbox args %v do not have the label %s", kind, args, label)
		}
	}
}

// A container from before the kind label is general.
func TestProfileOf(t *testing.T) {
	m, _, _ := codeRuntime(t, true)
	for _, tc := range []struct {
		labels map[string]string
		want   sandboxKind
	}{
		{nil, sandboxKindGeneral},
		{map[string]string{containerLabelKind: "general"}, sandboxKindGeneral},
		{map[string]string{containerLabelKind: "code"}, sandboxKindCode},
		{map[string]string{containerLabelKind: "unknown"}, sandboxKindGeneral},
	} {
		inspect := &containerInspect{}
		inspect.Config.Labels = tc.labels
		if got := m.profileOf(inspect).kind(); got != tc.want {
			t.Errorf("profileOf(%v).kind() = %q, want %q", tc.labels, got, tc.want)
		}
	}

	disabled, _, _ := codeRuntime(t, false)
	inspect := &containerInspect{}
	inspect.Config.Labels = map[string]string{containerLabelKind: "code"}
	if got := disabled.profileOf(inspect).kind(); got != sandboxKindCode {
		t.Errorf("code sandboxes disabled: profileOf(code label).kind() = %q, want %q", got, sandboxKindCode)
	}
}

func TestProfileFor(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		m, _, _ := codeRuntime(t, enabled)
		for _, opts := range []*runnerruntime.CreateOptions{nil, {}} {
			if profile, err := m.profileFor(opts); err != nil || profile.kind() != sandboxKindGeneral {
				t.Fatalf("enabled = %v: profileFor(%+v) = %v, %v; want the general profile", enabled, opts, profile, err)
			}
		}
		profile, err := m.profileFor(codeOptions())
		if !enabled {
			if !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
				t.Fatalf("disabled: profileFor(code) error = %v, want %v", err, runnerruntime.ErrCodeSandboxesUnsupported)
			}
			continue
		}
		if err != nil || profile.kind() != sandboxKindCode {
			t.Fatalf("enabled: profileFor(code) = %v, %v; want the code profile", profile, err)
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

func TestPreparePullsCodeImageOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		backend := &pullRecorder{fakeDockerBackend: &fakeDockerBackend{events: &[]string{}}}
		m := newRuntime(&config.Config{CodeSandboxesEnabled: enabled}, Config{SandboxImage: "sandbox-image", CodeImage: "code-image"}, backend)
		ctx, cancel := context.WithCancel(context.Background())
		m.Prepare(ctx)
		cancel()

		want := []string{"sandbox-image"}
		if enabled {
			want = append(want, "code-image")
		}
		got := backend.images()
		slices.Sort(got)
		slices.Sort(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("enabled = %v: pulled %v, want %v", enabled, got, want)
		}
		if (m.codeSandboxes != nil) != enabled {
			t.Fatalf("enabled = %v: runtime has a code profile = %v", enabled, m.codeSandboxes != nil)
		}
		if err := m.Ready(context.Background()); err != nil {
			t.Fatalf("enabled = %v: Ready() = %v", enabled, err)
		}
		select {
		case <-m.ReadyCh():
		default:
			t.Fatalf("enabled = %v: ReadyCh() is not closed", enabled)
		}
	}
}

// The runner is not ready while one of its images is not pulled, so it does
// not advertise a kind of sandbox that it cannot start.
func TestReadyWaitsForEveryImage(t *testing.T) {
	for _, blocked := range []string{"sandbox-image", "code-image"} {
		backend := &pullRecorder{fakeDockerBackend: &fakeDockerBackend{events: &[]string{}}, blocked: map[string]bool{blocked: true}}
		m := newRuntime(&config.Config{CodeSandboxesEnabled: true}, Config{SandboxImage: "sandbox-image", CodeImage: "code-image"}, backend)
		ctx, cancel := context.WithCancel(context.Background())
		prepared := make(chan struct{})
		go func() {
			m.Prepare(ctx)
			close(prepared)
		}()

		select {
		case <-prepared:
			t.Fatalf("blocked %s: Prepare() returned before every pull finished", blocked)
		case <-time.After(50 * time.Millisecond):
		}
		if err := m.Ready(context.Background()); !errors.Is(err, errImagesNotReady) {
			t.Fatalf("blocked %s: Ready() = %v, want %v", blocked, err, errImagesNotReady)
		}
		cancel()
		<-prepared
		if err := m.Ready(context.Background()); !errors.Is(err, errImagesNotReady) {
			t.Fatalf("blocked %s: Ready() after a canceled pull = %v, want %v", blocked, err, errImagesNotReady)
		}
	}
}

func TestWaitForCodeDaemonChecksHealthOnly(t *testing.T) {
	var paths []string
	var mu sync.Mutex
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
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
