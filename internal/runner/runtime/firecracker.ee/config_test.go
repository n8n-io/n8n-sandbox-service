package firecracker

import (
	"strings"
	"testing"
	"time"

	fcnetwork "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee/network"
)

func TestLoadConfigParsesDefaults(t *testing.T) {
	cfg, err := LoadConfig(1)
	if err != nil {
		t.Fatalf("LoadConfig() failed: %v", err)
	}

	if cfg.ProxyListenIP != "127.0.0.1" {
		t.Errorf("expected default proxy listen IP, got %s", cfg.ProxyListenIP)
	}
	if cfg.ProxyPortStart != 18081 {
		t.Errorf("expected default proxy port start 18081, got %d", cfg.ProxyPortStart)
	}
	if cfg.DaemonPort != 8081 {
		t.Errorf("expected default daemon port 8081, got %d", cfg.DaemonPort)
	}
}

func TestLoadConfigParsesOverrides(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_JAILER_BIN", "/custom/jailer")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_BIN", "/custom/firecracker")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_JAILER_BASE_DIR", "/custom/jailer-base")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_TEMPLATE_DIR", "/custom/template")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SNAPSHOT_MEM_PATH", "/custom/mem")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SNAPSHOT_STATE_PATH", "/custom/state")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_GUEST_IP", "10.0.0.2")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_HOST_TAP_DEVICE_NAME", "tap0")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_HOST_TAP_IP_CIDR", "10.0.0.1/24")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_DAEMON_PORT", "9090")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_PROXY_LISTEN_IP", "127.0.0.2")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_PROXY_PORT_START", "20000")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SOCKET_WAIT_ATTEMPTS", "9")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SOCKET_WAIT_INTERVAL_MS", "50")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_DAEMON_WAIT_TIMEOUT", "10s")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_MANIFEST_PATH", "/srv/firecracker/MANIFEST.json")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_EXPECTED_GIT_SHA", "deadbeef")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_CREATE_SNAPSHOT_SCRIPT", "/srv/firecracker/scripts/create-golden-snapshot.sh")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_DAEMON_BIN", "/srv/firecracker/bin/sandbox-daemon")

	cfg, err := LoadConfig(4)
	if err != nil {
		t.Fatalf("LoadConfig() failed: %v", err)
	}
	if cfg.JailerBin != "/custom/jailer" {
		t.Errorf("expected custom jailer bin, got %s", cfg.JailerBin)
	}
	if cfg.GuestIP != "10.0.0.2" {
		t.Errorf("expected guest IP 10.0.0.2, got %s", cfg.GuestIP)
	}
	if cfg.ProxyPortStart != 20000 {
		t.Errorf("expected proxy port start 20000, got %d", cfg.ProxyPortStart)
	}
	if cfg.ManifestPath != "/srv/firecracker/MANIFEST.json" {
		t.Errorf("expected manifest path, got %s", cfg.ManifestPath)
	}
	if cfg.ExpectedGitSHA != "deadbeef" {
		t.Errorf("expected git sha, got %s", cfg.ExpectedGitSHA)
	}
	if cfg.CreateSnapshotScript != "/srv/firecracker/scripts/create-golden-snapshot.sh" {
		t.Errorf("expected create snapshot script, got %s", cfg.CreateSnapshotScript)
	}
	if cfg.DaemonBin != "/srv/firecracker/bin/sandbox-daemon" {
		t.Errorf("expected daemon bin, got %s", cfg.DaemonBin)
	}
}

func TestLoadConfigVolumeBuildTimeout(t *testing.T) {
	cfg, err := LoadConfig(1)
	if err != nil {
		t.Fatalf("LoadConfig() failed: %v", err)
	}
	if cfg.VolumeBuildTimeout != 5*time.Minute {
		t.Errorf("default volume build timeout = %s, want 5m", cfg.VolumeBuildTimeout)
	}

	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_VOLUME_BUILD_TIMEOUT", "90s")
	if cfg, err = LoadConfig(1); err != nil || cfg.VolumeBuildTimeout != 90*time.Second {
		t.Errorf("LoadConfig() = %s, %v; want 1m30s", cfg.VolumeBuildTimeout, err)
	}

	for _, invalid := range []string{"0", "-1m", "soon", "90"} {
		t.Setenv("SANDBOX_RUNNER_FIRECRACKER_VOLUME_BUILD_TIMEOUT", invalid)
		if _, err := LoadConfig(1); err == nil || !strings.Contains(err.Error(), "SANDBOX_RUNNER_FIRECRACKER_VOLUME_BUILD_TIMEOUT") {
			t.Errorf("LoadConfig() with %q = %v, want the variable refused", invalid, err)
		}
	}
}

func TestLoadConfigRejectsSocketWaitIntervalOverflow(t *testing.T) {
	// One past the largest millisecond count a time.Duration holds.
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SOCKET_WAIT_INTERVAL_MS", "9223372036855")

	if _, err := LoadConfig(1); err == nil || !strings.Contains(err.Error(), "SANDBOX_RUNNER_FIRECRACKER_SOCKET_WAIT_INTERVAL_MS") {
		t.Fatalf("LoadConfig() error = %v, want the variable refused", err)
	}
}

func TestLoadConfigRequiresAnIPv4LoopbackProxyListenIP(t *testing.T) {
	for _, invalid := range []string{"0.0.0.0", "::", "::1", "10.0.0.4", "localhost"} {
		t.Setenv("SANDBOX_RUNNER_FIRECRACKER_PROXY_LISTEN_IP", invalid)
		if _, err := LoadConfig(1); err == nil || !strings.Contains(err.Error(), "SANDBOX_RUNNER_FIRECRACKER_PROXY_LISTEN_IP") {
			t.Errorf("LoadConfig() with %q = %v, want the variable refused", invalid, err)
		}
	}
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_PROXY_LISTEN_IP", "127.0.0.2")
	if _, err := LoadConfig(1); err != nil {
		t.Errorf("LoadConfig() with 127.0.0.2 = %v", err)
	}
}

func TestLoadConfigRejectsProxyRangeOverflow(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_PROXY_PORT_START", "65535")

	if _, err := LoadConfig(2); err == nil {
		t.Fatal("expected LoadConfig to reject overflowing proxy port range")
	}
}

func TestLoadConfigRejectsSplitSnapshotDirsWhenCreateScriptSet(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SNAPSHOT_MEM_PATH", "/srv/firecracker/snapshots/mem")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SNAPSHOT_STATE_PATH", "/var/firecracker/state")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_CREATE_SNAPSHOT_SCRIPT", "/srv/firecracker/scripts/create-golden-snapshot.sh")

	_, err := LoadConfig(1)
	if err == nil || !strings.Contains(err.Error(), "must be in the same directory") {
		t.Fatalf("LoadConfig() error = %v, want same-directory rejection", err)
	}
}

func TestLoadConfigAllowsSplitSnapshotDirsWithoutCreateScript(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SNAPSHOT_MEM_PATH", "/srv/firecracker/snapshots/mem")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_SNAPSHOT_STATE_PATH", "/var/firecracker/state")
	t.Setenv("SANDBOX_RUNNER_FIRECRACKER_CREATE_SNAPSHOT_SCRIPT", "")

	if _, err := LoadConfig(1); err != nil {
		t.Fatalf("LoadConfig() failed without create script: %v", err)
	}
}

func TestLoadConfigRejectsZeroCapacity(t *testing.T) {
	if _, err := LoadConfig(0); err == nil {
		t.Fatal("expected LoadConfig to reject zero capacity")
	}
}

// The wirer builds every slot at startup, so a slot the uplink addressing cannot
// name has to be refused at config time rather than fail on every pass.
func TestLoadConfigBoundsCapacityByUplinkAddressing(t *testing.T) {
	if _, err := LoadConfig(fcnetwork.MaxSlots); err != nil {
		t.Fatalf("LoadConfig(%d) failed at the addressing ceiling: %v", fcnetwork.MaxSlots, err)
	}
	_, err := LoadConfig(fcnetwork.MaxSlots + 1)
	if err == nil || !strings.Contains(err.Error(), "uplink addressing") {
		t.Fatalf("LoadConfig(%d) error = %v, want the uplink addressing ceiling", fcnetwork.MaxSlots+1, err)
	}
}
