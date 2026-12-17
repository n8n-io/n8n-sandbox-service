package compose_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	apiconfig "github.com/n8n-io/sandbox-service/internal/api/config"
	runnerconfig "github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

func TestLocalComposeConfig(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil && os.Getenv("CI") == "" {
		t.Skip("Docker Compose is not installed")
	}
	t.Chdir("../..")
	// Go's test cache cannot see files read by the Compose subprocess.
	for _, path := range []string{"compose.yaml", "compose.tls.yaml", "compose.linux.yaml", "compose.macos.yaml", "scripts/docker-compose-local.sh"} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command("bash", "scripts/docker-compose-local.sh", "config", "--format", "json")
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("render local Compose config: %v", err)
	}
	var stack struct {
		Services map[string]struct {
			Environment map[string]string
		}
	}
	if err := json.Unmarshal(output, &stack); err != nil {
		t.Fatal(err)
	}

	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "SANDBOX_") {
			t.Setenv(name, "")
		}
	}
	for _, service := range []string{"api", "runner-1", "runner-2"} {
		t.Run(service, func(t *testing.T) {
			for name, value := range stack.Services[service].Environment {
				t.Setenv(name, value)
			}
			kinds := loadSandboxKinds(t, service)
			for _, kind := range []runnerruntime.Kind{runnerruntime.KindGeneral, runnerruntime.KindCode} {
				if !kinds.Has(kind) {
					t.Errorf("missing sandbox kind %q", kind)
				}
			}
		})
	}
}

func loadSandboxKinds(t *testing.T, service string) runnerruntime.Kinds {
	t.Helper()
	if service == "api" {
		config, err := apiconfig.LoadAPI()
		if err != nil {
			t.Fatal(err)
		}
		return config.SandboxKinds
	}
	config, err := runnerconfig.Load()
	if err != nil {
		t.Fatal(err)
	}
	return config.SandboxKinds
}
