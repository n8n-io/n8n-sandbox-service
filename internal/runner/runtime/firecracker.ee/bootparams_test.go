package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/volume"
)

// testBootParams mirrors what create-golden-snapshot.sh writes for a default
// build, agreeing with testConfig so admission passes unless a test says
// otherwise.
func testBootParams(cfg Config) bootParams {
	return bootParams{
		SchemaVersion:     bootParamsSchemaVersion,
		VCPUCount:         1,
		MemSizeMiB:        512,
		KernelImagePath:   "/vmlinux",
		BootArgs:          "console=ttyS0 reboot=k panic=1 pci=off ipv6.disable=1 clocksource=kvm-clock init=/sandbox-daemon ip=172.16.0.10::172.16.0.1:255.255.255.0::eth0:off",
		RootfsDrivePath:   "/rootfs.ext4",
		VolumeDrives:      testVolumeDrives(8),
		GuestMAC:          "AA:FC:00:00:00:01",
		GuestIP:           cfg.GuestIP,
		HostTapDeviceName: cfg.HostTapDeviceName,
		DaemonPort:        cfg.DaemonPort,
	}
}

// testVolumeDrives is what create-golden-snapshot.sh records for count drives.
func testVolumeDrives(count int) []volumeDrive {
	drives := make([]volumeDrive, count)
	for index := range drives {
		drives[index] = volumeDrive{DriveID: fmt.Sprintf("vol%d", index), Path: fmt.Sprintf("/vol%d.img", index)}
	}
	return drives
}

func writeBootParams(t *testing.T, path string, params bootParams) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// useTestGoldenSnapshotDir repoints the runtime at a temp snapshot directory
// holding a valid boot.json, which admission requires.
func useTestGoldenSnapshotDir(t *testing.T, rt *Runtime) string {
	t.Helper()
	dir := t.TempDir()
	rt.config.SnapshotMemPath = filepath.Join(dir, "mem")
	rt.config.SnapshotStatePath = filepath.Join(dir, "state")
	writeBootParams(t, bootParamsPath(rt.config), testBootParams(rt.config))
	return dir
}

func TestBootParamsPathSitsBesideTheSnapshot(t *testing.T) {
	cfg := testConfig()
	want := "/srv/firecracker/snapshots/boot.json"
	if got := bootParamsPath(cfg); got != want {
		t.Fatalf("bootParamsPath() = %q, want %q", got, want)
	}
}

func TestLoadBootParamsAcceptsAValidSidecar(t *testing.T) {
	cfg := testConfig()
	path := filepath.Join(t.TempDir(), bootParamsFileName)
	writeBootParams(t, path, testBootParams(cfg))

	got, err := loadBootParams(path)
	if err != nil {
		t.Fatalf("loadBootParams() failed: %v", err)
	}
	if got.VCPUCount != 1 || got.MemSizeMiB != 512 {
		t.Fatalf("loadBootParams() = %+v, want vcpu 1 and 512 MiB", got)
	}
	if !strings.Contains(got.BootArgs, "init=/sandbox-daemon") {
		t.Fatalf("boot_args = %q, want the daemon init argument preserved verbatim", got.BootArgs)
	}
}

func TestLoadBootParamsAcceptsASidecarFromBeforeVolumeDrives(t *testing.T) {
	cfg := testConfig()
	params := testBootParams(cfg)
	params.SchemaVersion = bootParamsSchemaNoVolumeDrives
	params.VolumeDrives = nil
	path := filepath.Join(t.TempDir(), bootParamsFileName)
	writeBootParams(t, path, params)

	got, err := loadBootParams(path)
	if err != nil {
		t.Fatalf("loadBootParams() failed: %v", err)
	}
	if len(got.VolumeDrives) != 0 {
		t.Fatalf("volume_drives = %+v, want none", got.VolumeDrives)
	}
}

func TestLoadBootParamsRejectsUnusableSidecars(t *testing.T) {
	cfg := testConfig()

	tests := []struct {
		name    string
		mutate  func(*bootParams)
		wantErr string
	}{
		{"future schema", func(params *bootParams) { params.SchemaVersion = bootParamsSchemaVersion + 1 }, "schema_version"},
		{"no vcpus", func(params *bootParams) { params.VCPUCount = 0 }, "vcpu_count"},
		{"no memory", func(params *bootParams) { params.MemSizeMiB = 0 }, "mem_size_mib"},
		{"relative kernel", func(params *bootParams) { params.KernelImagePath = "vmlinux" }, "kernel_image_path"},
		{"relative rootfs", func(params *bootParams) { params.RootfsDrivePath = "rootfs.ext4" }, "rootfs_drive_path"},
		// Both are bind-mount targets under the jail root, so a path that climbs out
		// of it mounts a guest asset somewhere on the host instead.
		{"kernel outside the jail", func(params *bootParams) { params.KernelImagePath = "/../../etc/ssh/sshd_config" }, "kernel_image_path"},
		{"rootfs outside the jail", func(params *bootParams) { params.RootfsDrivePath = "/srv/../../rootfs.ext4" }, "rootfs_drive_path"},
		{"empty boot args", func(params *bootParams) { params.BootArgs = "  " }, "boot_args"},
		{"boot args without guest network", func(params *bootParams) { params.BootArgs = "console=ttyS0 init=/sandbox-daemon" }, "ip="},
		{"boot args without gateway", func(params *bootParams) { params.BootArgs = "console=ttyS0 ip=172.16.0.10" }, "gateway"},
		{"bad boot args gateway", func(params *bootParams) {
			params.BootArgs = "console=ttyS0 ip=172.16.0.10::not-an-ip:255.255.255.0::eth0:off"
		}, "gateway"},
		{"bad guest ip", func(params *bootParams) { params.GuestIP = "not-an-ip" }, "guest_ip"},
		{"bad guest mac", func(params *bootParams) { params.GuestMAC = "zz" }, "guest_mac"},
		{"no tap device", func(params *bootParams) { params.HostTapDeviceName = "" }, "host_tap_device_name"},
		{"bad daemon port", func(params *bootParams) { params.DaemonPort = 70000 }, "daemon_port"},
		{"volume drives in a schema 1 sidecar", func(params *bootParams) { params.SchemaVersion = bootParamsSchemaNoVolumeDrives }, "volume_drives"},
		{"too many volume drives", func(params *bootParams) { params.VolumeDrives = testVolumeDrives(volume.MaxDrives + 1) }, "volume_drives"},
		{"volume drive id out of order", func(params *bootParams) { params.VolumeDrives[1].DriveID = "vol7" }, "volume_drives[1] drive_id"},
		{"volume drive id with a path", func(params *bootParams) { params.VolumeDrives[0].DriveID = "../machine-config" }, "volume_drives[0] drive_id"},
		{"relative volume drive path", func(params *bootParams) { params.VolumeDrives[0].Path = "vol0.img" }, "volume_drives[0] path"},
		{"volume drive outside the jail", func(params *bootParams) { params.VolumeDrives[0].Path = "/../../etc/passwd" }, "volume_drives[0] path"},
		{"volume drive at the jail root", func(params *bootParams) { params.VolumeDrives[0].Path = "/" }, "volume_drives[0] path"},
		{"volume drive on the rootfs", func(params *bootParams) { params.VolumeDrives[0].Path = "/rootfs.ext4" }, "volume_drives[0] path"},
		{"volume drive on a file jailer creates", func(params *bootParams) { params.VolumeDrives[0].Path = "/dev/kvm" }, "volume_drives[0] path"},
		{"two volume drives on one path", func(params *bootParams) { params.VolumeDrives[1].Path = "/vol0.img" }, "volume_drives[1] path"},
		{"rootfs on a volume drive path", func(params *bootParams) { params.RootfsDrivePath = "/vol0.img" }, "volume_drives[0] path"},
		{"kernel on a volume drive path", func(params *bootParams) { params.KernelImagePath = "/vol0.img" }, "volume_drives[0] path"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := testBootParams(cfg)
			tt.mutate(&params)
			path := filepath.Join(t.TempDir(), bootParamsFileName)
			writeBootParams(t, path, params)

			_, err := loadBootParams(path)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("loadBootParams() error = %v, want one mentioning %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadBootParamsReportsMissingAndMalformedFiles(t *testing.T) {
	dir := t.TempDir()

	if _, err := loadBootParams(filepath.Join(dir, bootParamsFileName)); err == nil ||
		!strings.Contains(err.Error(), "read golden snapshot boot parameters") {
		t.Fatalf("loadBootParams() on missing file error = %v", err)
	}

	malformed := filepath.Join(dir, "malformed.json")
	if err := os.WriteFile(malformed, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadBootParams(malformed); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("loadBootParams() on malformed file error = %v", err)
	}
}

// Each of these is baked into the guest, so config that disagrees produces a
// sandbox that never answers rather than one that fails visibly.
func TestBootParamsMatchesConfigRejectsContradictions(t *testing.T) {
	cfg := testConfig()

	tests := []struct {
		name    string
		mutate  func(*bootParams)
		wantErr string
	}{
		{"guest ip", func(params *bootParams) { params.GuestIP = "10.0.0.5" }, "guest_ip"},
		// Same subnet as the runner's tap, so the admission canary would still
		// reach the guest while its egress route pointed at nothing.
		{"tap gateway", func(params *bootParams) {
			params.BootArgs = "console=ttyS0 init=/sandbox-daemon ip=172.16.0.10::172.16.0.2:255.255.255.0::eth0:off"
		}, "gateway"},
		{"tap device", func(params *bootParams) { params.HostTapDeviceName = "fc-tap-9" }, "host_tap_device_name"},
		{"daemon port", func(params *bootParams) { params.DaemonPort = 9999 }, "daemon_port"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := testBootParams(cfg)
			tt.mutate(&params)
			err := params.matchesConfig(cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("matchesConfig() error = %v, want one mentioning %q", err, tt.wantErr)
			}
		})
	}

	agreeing := testBootParams(cfg)
	if err := agreeing.matchesConfig(cfg); err != nil {
		t.Fatalf("matchesConfig() on agreeing config: %v", err)
	}
}

func TestPinSnapshotAssetsRequiresBootParams(t *testing.T) {
	rt := testRuntime(1)
	rt.deps.pathExists = func(string) bool { return true }
	dir := useTestGoldenSnapshotDir(t, rt)

	if err := rt.pinSnapshotAssets(); err != nil {
		t.Fatalf("pinSnapshotAssets() with a valid sidecar: %v", err)
	}

	if err := os.Remove(filepath.Join(dir, bootParamsFileName)); err != nil {
		t.Fatal(err)
	}
	if err := rt.pinSnapshotAssets(); err == nil || !strings.Contains(err.Error(), "boot parameters") {
		t.Fatalf("pinSnapshotAssets() without a sidecar error = %v", err)
	}
}

func TestPinSnapshotAssetsRejectsSnapshotBuiltForAnotherGuestIP(t *testing.T) {
	rt := testRuntime(1)
	rt.deps.pathExists = func(string) bool { return true }
	useTestGoldenSnapshotDir(t, rt)

	params := testBootParams(rt.config)
	params.GuestIP = "10.9.9.9"
	writeBootParams(t, bootParamsPath(rt.config), params)

	err := rt.pinSnapshotAssets()
	if err == nil || !strings.Contains(err.Error(), "guest_ip") {
		t.Fatalf("pinSnapshotAssets() error = %v, want a guest_ip mismatch", err)
	}
}

// A runner upgraded onto a host whose snapshot predates the sidecar has mem and
// state but no boot.json. The three have to describe the same build, so the
// whole set is rebuilt rather than the sidecar being invented from config.
func TestEnsureGoldenSnapshotRebuildsWhenOnlyBootParamsMissing(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "create.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	daemon := filepath.Join(dir, "sandbox-daemon")
	if err := os.WriteFile(daemon, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "snapshots")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rt := testRuntime(1)
	rt.config.CreateSnapshotScript = script
	rt.config.DaemonBin = daemon
	rt.config.SnapshotMemPath = filepath.Join(outDir, "snapshot_mem")
	rt.config.SnapshotStatePath = filepath.Join(outDir, "snapshot_state")
	bootPath := bootParamsPath(rt.config)

	for _, path := range []string{rt.config.SnapshotMemPath, rt.config.SnapshotStatePath} {
		if err := os.WriteFile(path, []byte{1}, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rt.deps.pathExists = func(path string) bool {
		if path == script || path == daemon {
			return true
		}
		_, err := os.Stat(path)
		return err == nil
	}
	var ran bool
	rt.deps.run = func(context.Context, string, ...string) error {
		ran = true
		writeBootParams(t, bootPath, testBootParams(rt.config))
		return nil
	}

	if err := rt.ensureGoldenSnapshot(context.Background()); err != nil {
		t.Fatalf("ensureGoldenSnapshot() failed: %v", err)
	}
	if !ran {
		t.Fatal("expected the create script to run when only boot.json is missing")
	}
}

// create-golden-snapshot.sh defaults to the same network settings as the runner,
// so a runner configured off those defaults has to tell the script what it is
// configured for. Otherwise the snapshot records the defaults, matchesConfig
// rejects it, and a runner that auto-creates its own snapshot never gets healthy.
func TestCreateSnapshotCommandCarriesRunnerNetworkSettings(t *testing.T) {
	cfg := testConfig()
	cfg.CreateSnapshotScript = "/srv/firecracker/scripts/create-golden-snapshot.sh"
	cfg.DaemonBin = "/srv/firecracker/bin/sandbox-daemon"
	cfg.GuestIP = "10.7.0.10"
	cfg.HostTapIPCIDR = "10.7.0.1/24"
	cfg.HostTapDeviceName = "fc-tap-9"
	cfg.DaemonPort = 9099

	cmd := createSnapshotCommand(cfg, "/srv/firecracker/snapshots", "/srv/firecracker/template/vmlinux", "/srv/firecracker/template/rootfs.ext4")
	for _, want := range []string{
		"GUEST_IP='10.7.0.10'",
		"HOST_TAP_IP_CIDR='10.7.0.1/24'",
		"HOST_TAP_DEVICE_NAME='fc-tap-9'",
		"DAEMON_PORT='9099'",
		"--daemon-bin '/srv/firecracker/bin/sandbox-daemon'",
		"--out '/srv/firecracker/snapshots'",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("createSnapshotCommand() = %q, want it to contain %q", cmd, want)
		}
	}
}

// Regeneration only replaces snapshot_mem/snapshot_state in the out directory.
// A configured path that is a copy of an older snapshot rather than a symlink to
// the generated file survives it, so the runner would restore that older
// snapshot while the fresh boot.json describes the new one.
func TestEnsureGoldenSnapshotRejectsSnapshotPathsThatSurviveRegeneration(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "create.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	daemon := filepath.Join(dir, "sandbox-daemon")
	if err := os.WriteFile(daemon, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "snapshots")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rt := testRuntime(1)
	rt.config.CreateSnapshotScript = script
	rt.config.DaemonBin = daemon
	rt.config.SnapshotMemPath = filepath.Join(outDir, "mem")
	rt.config.SnapshotStatePath = filepath.Join(outDir, "state")

	// Copies of a previous build, so the create script cannot repoint them.
	for _, path := range []string{rt.config.SnapshotMemPath, rt.config.SnapshotStatePath} {
		if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rt.deps.pathExists = func(path string) bool {
		if path == script || path == daemon {
			return true
		}
		_, err := os.Stat(path)
		return err == nil
	}
	rt.deps.run = func(context.Context, string, ...string) error {
		for _, name := range []string{"snapshot_mem", "snapshot_state"} {
			if err := os.WriteFile(filepath.Join(outDir, name), []byte("fresh"), 0o644); err != nil {
				return err
			}
		}
		writeBootParams(t, bootParamsPath(rt.config), testBootParams(rt.config))
		return nil
	}

	err := rt.ensureGoldenSnapshot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "snapshot_mem") {
		t.Fatalf("ensureGoldenSnapshot() error = %v, want it to name the generated snapshot_mem", err)
	}
	if !strings.Contains(err.Error(), rt.config.SnapshotMemPath) {
		t.Fatalf("ensureGoldenSnapshot() error = %v, want it to name the configured mem path", err)
	}
}

func TestEnsureGoldenSnapshotWithoutScriptNamesTheSidecar(t *testing.T) {
	rt := testRuntime(1)
	rt.config.CreateSnapshotScript = ""
	rt.deps.pathExists = func(path string) bool {
		return path != bootParamsPath(rt.config)
	}

	err := rt.ensureGoldenSnapshot(context.Background())
	if err == nil || !strings.Contains(err.Error(), bootParamsFileName) {
		t.Fatalf("ensureGoldenSnapshot() error = %v, want it to name %s", err, bootParamsFileName)
	}
	if !strings.Contains(err.Error(), "create-golden-snapshot.sh") {
		t.Fatalf("ensureGoldenSnapshot() error = %v, want it to name the script to re-run", err)
	}
}
