package docker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

type fakeDockerBackend struct {
	events         *[]string
	containerID    string
	ip             string
	containerIPErr error
	stopErr        error
	// network the container was created on, and the one inspect reports.
	network       string
	bifrostSocket string
	// mounts the container was created with.
	mounts []volumeMount
	// image, limits and kind the container was created with. Inspect reports
	// the kind label.
	image     string
	limits    *ResourceLimits
	kind      sandboxkind.Kind
	createErr error
	removeErr error
	// created is whether the container exists, as far as create and remove
	// know.
	created bool
	// mu guards events and the fields above, for tests that call the runtime
	// from several goroutines.
	mu sync.Mutex
	// found is what findContainerByLabels returns; the container if nil.
	found func(filters []string) []string
}

func (f *fakeDockerBackend) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.events = append(*f.events, event)
}

func (f *fakeDockerBackend) isCreated() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created
}

func (f *fakeDockerBackend) ping(context.Context) error {
	return errors.New("unexpected ping")
}

func (f *fakeDockerBackend) createContainer(_ context.Context, spec containerSpec) (string, error) {
	f.record("create")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.network = spec.network
	f.bifrostSocket = spec.bifrostSocket
	f.mounts = spec.mounts
	f.image, f.limits, f.kind = spec.image, spec.limits, spec.kind
	if f.createErr != nil {
		return "", f.createErr
	}
	f.created = true
	return f.containerID, nil
}

func (f *fakeDockerBackend) startContainer(context.Context, string) error {
	f.record("start")
	return nil
}

func (f *fakeDockerBackend) stopContainer(context.Context, string) error {
	f.record("stop")
	return f.stopErr
}

func (f *fakeDockerBackend) removeContainer(ctx context.Context, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.record("remove")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr == nil {
		f.created = false
	}
	return f.removeErr
}

func (f *fakeDockerBackend) containerIP(context.Context, string) (string, error) {
	f.record("containerIP")
	if f.containerIPErr != nil {
		return "", f.containerIPErr
	}
	return f.ip, nil
}

func (f *fakeDockerBackend) inspectContainer(context.Context, string) (*containerInspect, error) {
	f.record("inspect")
	inspect := &containerInspect{
		ID:    f.containerID,
		State: containerState{Status: containerStatusExited},
	}
	if f.network != "" {
		// A stopped container keeps its network attachment; only the address is gone.
		inspect.NetworkSettings.Networks = map[string]struct {
			IPAddress string `json:"IPAddress"`
		}{f.network: {}}
	}
	if f.kind != "" {
		inspect.Config.Labels = map[string]string{containerLabelKind: string(f.kind)}
	}
	return inspect, nil
}

func (f *fakeDockerBackend) inspectNetwork(context.Context, string) (*networkInspect, error) {
	return nil, errors.New("unexpected inspectNetwork")
}

func (f *fakeDockerBackend) findContainerByLabels(_ context.Context, filters ...string) ([]string, error) {
	f.record("find")
	if f.found != nil {
		return f.found(filters), nil
	}
	return []string{f.containerID}, nil
}

func (f *fakeDockerBackend) pullImage(context.Context, string) error {
	return errors.New("unexpected pullImage")
}

func (f *fakeDockerBackend) watchContainerDeaths(context.Context, func(string, string)) error {
	return errors.New("unexpected watchContainerDeaths")
}

func (f *fakeDockerBackend) run(context.Context, ...string) (string, error) {
	return "", errors.New("unexpected run")
}

func TestDockerLimitArgs(t *testing.T) {
	limits := &ResourceLimits{
		MemoryMB:   512,
		CPUPercent: 150,
		PidsMax:    128,
	}

	got := dockerLimitArgs(limits)
	want := []string{"--memory", "512m", "--cpus", "1.50", "--pids-limit", "128"}
	if len(got) != len(want) {
		t.Fatalf("dockerLimitArgs() = %#v, want %#v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("dockerLimitArgs()[%d] = %q, want %q", index, got[index], want[index])
		}
	}
}

func TestDockerContainerCreateArgs(t *testing.T) {
	limits := &ResourceLimits{
		MemoryMB:   512,
		CPUPercent: 150,
		PidsMax:    128,
		DiskMB:     1024,
	}

	got := dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "sandbox-image", network: runnerNoEgressNetwork, limits: limits, enableCgroups: true, kind: sandboxkind.General, bifrostSocket: "/private/relay.sock"}, []string{"1.1.1.1", "8.8.8.8"}, false)
	want := []string{
		"container", "create",
		"--name", "sandbox-name",
		"--hostname", "sandbox",
		"--restart", "unless-stopped",
		"--network", runnerNoEgressNetwork,
		"--label", containerLabelManaged + "=" + containerLabelManagedVal,
		"--label", containerLabelSandboxID + "=sandbox-id",
		"--label", containerLabelKind + "=general",
		"--user", "1000:1000",
		"--env", "HOME=/home/user",
		"--env", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--sysctl", "net.ipv6.conf.all.disable_ipv6=1",
		"--sysctl", "net.ipv6.conf.default.disable_ipv6=1",
		"--sysctl", "net.ipv6.conf.lo.disable_ipv6=1",
		"--dns", "1.1.1.1",
		"--dns", "8.8.8.8",
		"--dns-search", ".",
		"--memory", "512m",
		"--cpus", "1.50",
		"--pids-limit", "128",
		"--storage-opt", "size=1024m",
		"--mount", "type=bind,source=/private/relay.sock,target=/run/bifrost.sock,readonly",
		"sandbox-image",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dockerContainerCreateArgs() = %#v, want %#v", got, want)
	}
}

// IPv6 is assumed present and disabled in the container, unless the host is
// IPv4-only: there the net.ipv6 sysctls don't exist and docker refuses to
// create the container.
func TestDockerContainerCreateArgsSkipIPv6SysctlsOnIPv4OnlyHost(t *testing.T) {
	sysctls := func(args []string) []string {
		var got []string
		for index := 0; index+1 < len(args); index++ {
			if args[index] == "--sysctl" {
				got = append(got, args[index+1])
				index++
			}
		}
		return got
	}

	got := sysctls(dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "sandbox-image", network: runnerBridgeNetwork, kind: sandboxkind.General}, nil, false))
	want := []string{
		"net.ipv6.conf.all.disable_ipv6=1",
		"net.ipv6.conf.default.disable_ipv6=1",
		"net.ipv6.conf.lo.disable_ipv6=1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sysctls by default = %#v, want %#v", got, want)
	}

	if got := sysctls(dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "sandbox-image", network: runnerBridgeNetwork, kind: sandboxkind.General}, nil, true)); got != nil {
		t.Fatalf("sysctls on IPv4-only host = %#v, want nil", got)
	}
}

// Only an explicit ipv6.disable=1 skips the sysctls. A missing parameter file
// (IPv6 module not loaded) keeps IPv6 disabled in the container.
func TestHostOnlyIPv4(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"1\n", true},
		{"0\n", false},
		{"", false},
	} {
		path := filepath.Join(dir, "disable")
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := hostOnlyIPv4(path); got != tc.want {
			t.Fatalf("hostOnlyIPv4 with %q = %v, want %v", tc.content, got, tc.want)
		}
	}
	if hostOnlyIPv4(filepath.Join(dir, "missing")) {
		t.Fatal("hostOnlyIPv4 for a missing file = true, want false")
	}
}

func TestExplainIPv6SysctlError(t *testing.T) {
	if explainIPv6SysctlError(nil) != nil {
		t.Fatal("explainIPv6SysctlError(nil) != nil")
	}

	other := errors.New("docker container start abc: Error response from daemon: no such container")
	if got := explainIPv6SysctlError(other); got != other { //nolint:errorlint // The error must come back unchanged.
		t.Fatalf("unrelated error rewritten: %v", got)
	}

	sysctlErr := errors.New("docker container start abc: Error response from daemon: failed to create task for container: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: open sysctl net.ipv6.conf.default.disable_ipv6 file: unsafe procfs detected: openat2 fsmount:fscontext:proc/./sys/net/ipv6/conf/default/disable_ipv6: no such file or directory: exit status 1")
	got := explainIPv6SysctlError(sysctlErr)
	if !errors.Is(got, sysctlErr) {
		t.Fatalf("explained error does not wrap the original: %v", got)
	}
	if !strings.Contains(got.Error(), "ipv6 module is loaded") {
		t.Fatalf("explained error lacks the cause: %v", got)
	}
}

// Without configured servers the container keeps Docker's default DNS, which
// is what runners did before the setting existed.
func TestDockerDNSArgsOnlyWhenConfigured(t *testing.T) {
	if got := dockerDNSArgs(nil); got != nil {
		t.Fatalf("dockerDNSArgs(nil) = %#v, want nil", got)
	}
	got := dockerDNSArgs([]string{"8.8.8.8"})
	want := []string{"--dns", "8.8.8.8", "--dns-search", "."}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dockerDNSArgs() = %#v, want %#v", got, want)
	}
}

// Comparing every extracted flag against the whole policy is what catches a
// --cap-add creeping back in: it shows up as an extra pair.
func TestDockerContainerCreateArgsAlwaysApplySecurityPolicy(t *testing.T) {
	want := []string{
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
	}

	for _, enableCgroups := range []bool{false, true} {
		gotArgs := dockerContainerCreateArgs(containerSpec{sandboxID: "sandbox-id", name: "sandbox-name", image: "sandbox-image", network: runnerBridgeNetwork, enableCgroups: enableCgroups, kind: sandboxkind.General}, nil, false)
		var got []string
		for index := 0; index < len(gotArgs); index++ {
			if gotArgs[index] != "--cap-drop" && gotArgs[index] != "--cap-add" && gotArgs[index] != "--security-opt" {
				continue
			}
			if index+1 >= len(gotArgs) {
				t.Fatalf("security flag %q has no value", gotArgs[index])
			}
			got = append(got, gotArgs[index], gotArgs[index+1])
			index++
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("security args with enableCgroups=%v = %#v, want %#v", enableCgroups, got, want)
		}
	}
}

func TestDockerDiskQuotaArgs(t *testing.T) {
	tests := []struct {
		name   string
		limits *ResourceLimits
		want   []string
	}{
		{name: "set", limits: &ResourceLimits{DiskMB: 1024}, want: []string{"--storage-opt", "size=1024m"}},
		{name: "zero", limits: &ResourceLimits{DiskMB: 0}, want: nil},
		{name: "nil", limits: nil, want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dockerDiskQuotaArgs(tc.limits)
			if len(got) != len(tc.want) {
				t.Fatalf("dockerDiskQuotaArgs() = %#v, want %#v", got, tc.want)
			}
			for index := range tc.want {
				if got[index] != tc.want[index] {
					t.Fatalf("dockerDiskQuotaArgs()[%d] = %q, want %q", index, got[index], tc.want[index])
				}
			}
		})
	}
}

func TestDefaultLimitsAppliesDiskQuotaOnlyWhenActive(t *testing.T) {
	// xfs project quotas only enforce when the runner's storage pool was set
	// up successfully (signaled by DiskQuotaActive). Otherwise we must not
	// emit `--storage-opt size=`, regardless of the configured default.
	tests := []struct {
		name   string
		active bool
		want   int64
	}{
		{name: "active", active: true, want: 1024},
		{name: "inactive", active: false, want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runtime := &Runtime{
				runnerConfig: &config.Config{SandboxKinds: generalKind},
				config: Config{
					DiskQuotaActive:    tc.active,
					DefaultDiskQuotaMB: 1024,
				},
			}
			if got := runtime.defaultLimits().DiskMB; got != tc.want {
				t.Errorf("defaultLimits().DiskMB = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestContainerStatePredicates(t *testing.T) {
	tests := []struct {
		name      string
		state     containerState
		wantReady bool
		wantStart bool
	}{
		{
			name:      "running",
			state:     containerState{Status: containerStatusRunning, Running: true},
			wantReady: true,
		},
		{
			name:      "created",
			state:     containerState{Status: containerStatusCreated},
			wantStart: true,
		},
		{
			name:      "exited",
			state:     containerState{Status: containerStatusExited},
			wantStart: true,
		},
		{
			name:  "paused",
			state: containerState{Status: containerStatusPaused, Running: true, Paused: true},
		},
		{
			name:  "restarting",
			state: containerState{Status: containerStatusRestarting, Restarting: true},
		},
		{
			name:  "dead",
			state: containerState{Status: containerStatusDead, Dead: true},
		},
		{
			name:  "removing",
			state: containerState{Status: containerStatusRemoving},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContainerReady(tc.state); got != tc.wantReady {
				t.Fatalf("isContainerReady() = %v, want %v", got, tc.wantReady)
			}
			if got := canStartContainer(tc.state); got != tc.wantStart {
				t.Fatalf("canStartContainer() = %v, want %v", got, tc.wantStart)
			}
		})
	}
}

// A caller that stops waiting, such as an API whose deadline passed, must not
// cut the delete short: the API may already have dropped its record, and the
// container would be left behind.
func TestDeleteSandboxCompletesAfterCallerContextCanceled(t *testing.T) {
	events := []string{}
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, &fakeDockerBackend{events: &events, containerID: "container-1"})
	runtime.teardownRules = func(string) error { return nil }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runtime.DeleteSandbox(ctx, "sandbox-id"); err != nil {
		t.Fatalf("DeleteSandbox() with a canceled caller context failed: %v", err)
	}
	if want := []string{"find", "remove"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

func TestEnsureSandboxRunningCleansUpStartedContainerOnWakeFailures(t *testing.T) {
	tests := []struct {
		name        string
		containerIP string
		ipErr       error
		policyErr   error
		waitErr     error
		wantEvents  []string
	}{
		{
			name:       "container ip fails",
			ipErr:      errors.New("no container ip"),
			wantEvents: []string{"find", "inspect", "start", "containerIP", "stop", "teardown"},
		},
		{
			name:        "apply policy fails",
			containerIP: "172.18.0.2",
			policyErr:   errors.New("iptables failed"),
			wantEvents:  []string{"find", "inspect", "start", "containerIP", "applyPolicy", "stop", "teardown"},
		},
		{
			name:        "wait for daemon fails",
			containerIP: "172.18.0.2",
			waitErr:     errors.New("daemon never ready"),
			wantEvents:  []string{"find", "inspect", "start", "containerIP", "applyPolicy", "waitForDaemon", "stop", "teardown"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{}
			const containerID = "container-1"
			runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, &fakeDockerBackend{
				events:         &events,
				containerID:    containerID,
				ip:             tc.containerIP,
				containerIPErr: tc.ipErr,
			})
			runtime.applyPolicy = func(bridgeIface, gotID, sourceIP, gatewayIP string, port int, _ bool) error {
				events = append(events, "applyPolicy")
				if gotID != containerID {
					t.Fatalf("applyPolicy containerID = %q, want %q", gotID, containerID)
				}
				return tc.policyErr
			}
			runtime.teardownRules = func(gotID string) error {
				events = append(events, "teardown")
				if gotID != containerID {
					t.Fatalf("teardownRules containerID = %q, want %q", gotID, containerID)
				}
				return nil
			}
			runtime.waitForDaemon = func(context.Context, string) error {
				events = append(events, "waitForDaemon")
				if tc.waitErr != nil {
					return tc.waitErr
				}
				return nil
			}

			_, err := runtime.ensureSandboxRunningOnce(context.Background(), "sandbox-id")
			if err == nil {
				t.Fatal("expected wake to fail")
			}
			if !reflect.DeepEqual(events, tc.wantEvents) {
				t.Fatalf("events = %v, want %v", events, tc.wantEvents)
			}
		})
	}
}

func TestCreateContainerCleansUpAfterContextCancellation(t *testing.T) {
	events := []string{}
	const containerID = "container-1"
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, &fakeDockerBackend{
		events:      &events,
		containerID: containerID,
		ip:          "172.18.0.2",
	})
	runtime.imagesReady.Store(true)
	runtime.applyPolicy = func(string, string, string, string, int, bool) error {
		events = append(events, "applyPolicy")
		return nil
	}
	runtime.teardownRules = func(string) error {
		events = append(events, "teardown")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.waitForDaemon = func(ctx context.Context, _ string) error {
		events = append(events, "waitForDaemon")
		cancel()
		return ctx.Err()
	}

	if _, err := runtime.CreateContainer(ctx, "sandbox-id-1234", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateContainer() error = %v, want %v", err, context.Canceled)
	}
	wantEvents := []string{"create", "start", "containerIP", "applyPolicy", "waitForDaemon", "remove", "teardown"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
}

// The egress mode picks the network a container is created on, and the policy
// applied on create and again on wake is that network's: the bridge the wake
// reads from the stopped container's attachment, not a runner-wide default.
func TestCreateAndWakeApplyTheNetworkPolicyOfTheSandboxEgress(t *testing.T) {
	type policyCall struct {
		bridgeIface, gatewayIP string
		blockEgress            bool
	}
	const bifrostSocket = "/tmp/example.sock"
	for _, tc := range []struct {
		name        string
		opts        *runnerruntime.CreateOptions
		wantNetwork string
		wantSocket  string
		wantPolicy  policyCall
	}{
		{
			name:        "default is the public bridge",
			opts:        nil,
			wantNetwork: runnerBridgeNetwork,
			wantPolicy:  policyCall{"runner-bridge", "172.18.0.1", false},
		},
		{
			name:        "bifrost uses the no-egress bridge and inference socket",
			opts:        &runnerruntime.CreateOptions{Egress: runnerruntime.EgressBifrost},
			wantNetwork: runnerNoEgressNetwork,
			wantSocket:  bifrostSocket,
			wantPolicy:  policyCall{runnerNoEgressBridge, "172.19.0.1", true},
		},
		{
			name:        "egress none is the no-egress bridge",
			opts:        &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone},
			wantNetwork: runnerNoEgressNetwork,
			wantPolicy:  policyCall{runnerNoEgressBridge, "172.19.0.1", true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{}
			backend := &fakeDockerBackend{events: &events, containerID: "container-1", ip: "172.18.0.2"}
			runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, backend)
			runtime.publicNetwork.iface, runtime.publicNetwork.gatewayIP = "runner-bridge", "172.18.0.1"
			runtime.noEgressNetwork.iface, runtime.noEgressNetwork.gatewayIP = runnerNoEgressBridge, "172.19.0.1"
			runtime.bifrostSocket = bifrostSocket
			runtime.imagesReady.Store(true)
			var policies []policyCall
			runtime.applyPolicy = func(bridgeIface, _, _, gatewayIP string, _ int, blockEgress bool) error {
				policies = append(policies, policyCall{bridgeIface, gatewayIP, blockEgress})
				return nil
			}
			runtime.teardownRules = func(string) error { return nil }
			runtime.waitForDaemon = func(context.Context, string) error { return nil }

			if _, err := runtime.CreateContainer(context.Background(), "sandbox-id-1234", tc.opts); err != nil {
				t.Fatalf("CreateContainer() failed: %v", err)
			}
			if backend.bifrostSocket != tc.wantSocket {
				t.Fatalf("socket = %q, want %q", backend.bifrostSocket, tc.wantSocket)
			}
			if backend.network != tc.wantNetwork {
				t.Fatalf("created on network %q, want %q", backend.network, tc.wantNetwork)
			}
			if _, err := runtime.ensureSandboxRunningOnce(context.Background(), "sandbox-id-1234"); err != nil {
				t.Fatalf("ensureSandboxRunningOnce() failed: %v", err)
			}
			want := []policyCall{tc.wantPolicy, tc.wantPolicy}
			if !reflect.DeepEqual(policies, want) {
				t.Fatalf("policies applied = %+v, want %+v", policies, want)
			}
		})
	}
}

func TestEnsureSandboxRunningFailedWakeAfterNetworkDetachStopsContainerAndRemovesRules(t *testing.T) {
	events := []string{}
	const containerID = "container-1"
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, &fakeDockerBackend{
		events:      &events,
		containerID: containerID,
		containerIPErr: fmt.Errorf(
			"%w: container %s has no IP on a runner network",
			ErrSandboxNetworkUnavailable,
			containerID,
		),
	})
	runtime.applyPolicy = func(string, string, string, string, int, bool) error {
		return fmt.Errorf("unexpected applyPolicy")
	}
	runtime.teardownRules = func(gotID string) error {
		events = append(events, "teardown")
		if gotID != containerID {
			t.Fatalf("teardownRules containerID = %q, want %q", gotID, containerID)
		}
		return nil
	}
	runtime.waitForDaemon = func(context.Context, string) error {
		return fmt.Errorf("unexpected waitForDaemon")
	}

	_, err := runtime.ensureSandboxRunningOnce(context.Background(), "sandbox-id")
	if !errors.Is(err, ErrSandboxNetworkUnavailable) {
		t.Fatalf("ensureSandboxRunningOnce() error = %v, want %v", err, ErrSandboxNetworkUnavailable)
	}
	wantEvents := []string{"find", "inspect", "start", "containerIP", "stop", "teardown"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
}

func TestEnsureSandboxRunningLeavesRulesWhenWakeCleanupCannotStopContainer(t *testing.T) {
	events := []string{}
	const containerID = "container-1"
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, &fakeDockerBackend{
		events:         &events,
		containerID:    containerID,
		containerIPErr: errors.New("no container ip"),
		stopErr:        errors.New("stop failed"),
	})
	runtime.teardownRules = func(string) error {
		events = append(events, "teardown")
		return nil
	}

	_, err := runtime.ensureSandboxRunningOnce(context.Background(), "sandbox-id")
	if err == nil {
		t.Fatal("expected wake to fail")
	}
	wantEvents := []string{"find", "inspect", "start", "containerIP", "stop"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
}

func TestEnsureSandboxRunningDoesNotCleanUpAfterSuccessfulWake(t *testing.T) {
	events := []string{}
	const containerID = "container-1"
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, &fakeDockerBackend{
		events:      &events,
		containerID: containerID,
		ip:          "172.18.0.2",
	})
	runtime.applyPolicy = func(string, string, string, string, int, bool) error {
		events = append(events, "applyPolicy")
		return nil
	}
	runtime.teardownRules = func(string) error {
		return fmt.Errorf("unexpected teardown")
	}
	runtime.waitForDaemon = func(context.Context, string) error {
		events = append(events, "waitForDaemon")
		return nil
	}

	if _, err := runtime.ensureSandboxRunningOnce(context.Background(), "sandbox-id"); err != nil {
		t.Fatalf("ensureSandboxRunningOnce() failed: %v", err)
	}
	wantEvents := []string{"find", "inspect", "start", "containerIP", "applyPolicy", "waitForDaemon"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
}

func TestIsDockerNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "container not found",
			err:  errors.New("Error response from daemon: No such container: sandbox-1"),
			want: true,
		},
		{
			name: "network not found",
			err:  errors.New("Error response from daemon: No such network: runner-bridge"),
			want: true,
		},
		{
			name: "image not found",
			err:  errors.New("Error response from daemon: No such image: sandbox-custom-1"),
			want: true,
		},
		{
			name: "generic error",
			err:  errors.New("Cannot connect to the Docker daemon"),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDockerNotFound(tc.err); got != tc.want {
				t.Fatalf("isDockerNotFound() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The target would pass the readiness check, so only an unfollowed redirect keeps
// waitForDaemon waiting. The 307 would carry the exec body along if followed.
func TestWaitForDaemonRefusesRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = writer.Write([]byte(`{"seq":0,"type":"exit","exit_code":0}` + "\n"))
	}))
	defer target.Close()
	var daemonHits atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		daemonHits.Add(1)
		http.Redirect(writer, request, target.URL+request.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer daemon.Close()

	// Long enough for a few of waitForDaemon's 200ms polls.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForDaemon(ctx, daemon.URL); err == nil {
		t.Fatal("waitForDaemon() succeeded through a redirect")
	}
	if got := daemonHits.Load(); got == 0 {
		t.Fatal("daemon served no request, so no redirect was refused")
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target hits = %d, want 0", got)
	}
}
