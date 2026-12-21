package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

func codeSandboxCount(t *testing.T, sandboxStore store.SandboxStore) int {
	t.Helper()
	stored, err := sandboxStore.List(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return len(stored)
}

func TestCreateCodeSandboxAttachesTheRuntimeVolume(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	const name = "code-runtime-n8n-js-2.42.0-rc.1_build5"
	digest := publishCodeRuntimeVolume(t, router, "admin-key", name)

	rr := postCreateCodeSandbox(t, router, "admin-key", strings.Replace(codeCreateBody, `"2.42.0"`, `"2.42.0-RC.1+build5"`, 1))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}

	sent, err := runnerruntime.ParseCreateOptions(fake.createOptionsJSON[0])
	if err != nil || len(sent.Volumes) != 1 {
		t.Fatalf("runner got %q, %v; want one volume", fake.createOptionsJSON[0], err)
	}
	if got := sent.Volumes[0]; "sha256:"+got.SHA256 != digest || got.MountPath != codetask.RuntimeMountPath ||
		got.Scope != volume.SharedScope || got.Optional || got.URL == "" {
		t.Fatalf("runner volume = %+v, want the required shared volume %s at %s", got, digest, codetask.RuntimeMountPath)
	}

	var stored []volumes.SandboxVolume
	if err := json.Unmarshal([]byte(mustGet(t, sandboxStore, decodeCodeSandbox(t, rr).ID).Volumes), &stored); err != nil {
		t.Fatalf("stored volumes: %v", err)
	}
	want := volumes.SandboxVolume{Name: name, Digest: digest, Scope: volume.SharedScope, MountPath: codetask.RuntimeMountPath, Attached: true}
	if len(stored) != 1 || stored[0] != want {
		t.Fatalf("stored volumes = %+v, want %+v", stored, want)
	}
}

func TestCreateCodeSandboxRefusesAVersionWithoutRuntimeVolume(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"capped","max_sandboxes":1}`)

	for name, body := range map[string]string{
		"unknown version":              strings.Replace(codeCreateBody, `"2.42.0"`, `"2.43.0"`, 1),
		"runtime without this version": strings.Replace(codeCreateBody, `"n8n-js"`, `"n8n-python"`, 1),
	} {
		rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, body)
		if rr.Code != http.StatusUnprocessableEntity || reasonOf(t, rr) != "runtime_volume_not_found" {
			t.Errorf("%s: got %d body=%s, want %d runtime_volume_not_found", name, rr.Code, rr.Body.String(), http.StatusUnprocessableEntity)
		}
	}
	if createCount := fake.creates(); createCount != 0 {
		t.Fatalf("runner creates = %d, want 0", createCount)
	}
	if sandboxCount := codeSandboxCount(t, sandboxStore); sandboxCount != 0 {
		t.Fatalf("stored %d sandboxes, want none", sandboxCount)
	}
	// A refused create holds no quota slot.
	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusCreated {
		t.Fatalf("create after refusals: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	// The runtime volume is checked before the quota.
	other := strings.Replace(strings.Replace(codeCreateBody, `"2.42.0"`, `"2.43.0"`, 1), `"scope-1"`, `"scope-2"`, 1)
	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, other); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("create without runtime volume at quota: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusUnprocessableEntity)
	}
}

func TestCreateCodeSandboxWithoutVolumeStore(t *testing.T) {
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.APIKeys = map[string]struct{}{"admin-key": {}}
	router, err := NewGatewayRouter(sandboxStore, cfg, newRegistryWithRunner(t, &fakeSandboxControl{}), metrics.NewAPIRecorder(false), NewActivityRecorder(sandboxStore, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusUnprocessableEntity || reasonOf(t, rr) != "runtime_volume_not_found" {
		t.Fatalf("create: got %d body=%s, want %d runtime_volume_not_found", rr.Code, rr.Body.String(), http.StatusUnprocessableEntity)
	}
}

func TestCreateCodeSandboxVolumeStoreUnavailable(t *testing.T) {
	env := newVolumeCreateEnv(t)
	env.publish(t, codeTestRuntimeVolume)
	env.objects.fail = true

	rr := postCreateCodeSandbox(t, env.router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusServiceUnavailable || reasonOf(t, rr) != "runtime_volume_store_unavailable" || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("create: got %d body=%s, want %d runtime_volume_store_unavailable with Retry-After", rr.Code, rr.Body.String(), http.StatusServiceUnavailable)
	}
	if createCount := env.runner.creates(); createCount != 0 {
		t.Fatalf("runner creates = %d, want 0", createCount)
	}

	env.objects.fail = false
	if rr := postCreateCodeSandbox(t, env.router, "admin-key", codeCreateBody); rr.Code != http.StatusCreated {
		t.Fatalf("create with the store back: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
}

// A runner that does not attach the runtime volume leaves a sandbox that
// cannot run a task, so the sandbox is rolled back.
func TestCreateCodeSandboxRunnerDidNotAttachTheRuntimeVolume(t *testing.T) {
	for name, applied := range map[string]func(string) string{
		"volumes ignored": func(string) string { return `{"egress":"none","code_options":{"memory_mb":1024}}` },
		"volume not attached": func(createOptionsJSON string) string {
			options, _ := runnerruntime.ParseCreateOptions(createOptionsJSON)
			echo, _ := json.Marshal(options.Applied(map[int]string{0: runnerruntime.VolumeLeftOutDownload}))
			return string(echo)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeSandboxControl{applied: applied}
			router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)

			rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
			if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "runtime volume") {
				t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadGateway)
			}
			if _, deleted := fake.calls(); len(deleted) != 1 {
				t.Fatalf("runner deletes = %v, want the rolled back create", deleted)
			}
			if sandboxCount := codeSandboxCount(t, sandboxStore); sandboxCount != 0 {
				t.Fatalf("stored %d sandboxes, want none", sandboxCount)
			}
		})
	}
}

// Every runtimeVersion the create accepts gives a volume request the attacher
// accepts.
func TestCodeRuntimeVolumeRequestIsValid(t *testing.T) {
	for _, runtime := range []string{codeRuntimeJS, codeRuntimePython} {
		for _, version := range []string{"1", "2.42.0", "2.42.0-RC.1+build5", "A+B-c.9", "a" + strings.Repeat("+", 62) + "Z", strings.Repeat("9", 64)} {
			req := &createCodeSandboxRequest{Name: "scope-1", Runtime: runtime, RuntimeVersion: version, MaxConcurrency: 1, MemoryMb: 64}
			if err := req.validate(); err != nil {
				t.Fatalf("validate %s %q: %v", runtime, version, err)
			}
			if err := volumes.ValidateRequests([]volumes.CreateVolumeRequest{req.runtimeVolume()}); err != nil {
				t.Errorf("runtime volume of %s %q: %v", runtime, version, err)
			}
		}
	}
}
