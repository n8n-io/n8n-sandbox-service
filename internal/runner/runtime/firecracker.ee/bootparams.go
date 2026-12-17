// Read and check the boot parameters file that the golden snapshot build writes
// next to the snapshot. A cold boot replays these values.

package firecracker

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/n8n-io/sandbox-service/internal/volume"
)

const (
	// bootParamsFileName is written by create-golden-snapshot.sh into the same
	// --out directory as snapshot_mem and snapshot_state.
	bootParamsFileName = "boot.json"

	// bootParamsSchemaVersion is the current sidecar layout. Version 1 predates
	// volume drives and is still read. A newer one is rejected rather than
	// guessed at.
	bootParamsSchemaVersion        = 2
	bootParamsSchemaNoVolumeDrives = 1
)

// volumeDrive is a read-only drive the golden snapshot reserves for a volume.
type volumeDrive struct {
	DriveID string `json:"drive_id"`
	Path    string `json:"path"`
}

// bootParams records the machine configuration a golden snapshot was actually
// built with. Memory, vCPUs and the kernel command line are chosen by
// create-golden-snapshot.sh and have no equivalent in the runner's own
// configuration, so without this sidecar a cold boot would have to invent
// them. Recovery replays these values verbatim, which also keeps a sandbox
// pinned to the snapshot lineage it was created from once there are several.
type bootParams struct {
	SchemaVersion   int    `json:"schema_version"`
	VCPUCount       int    `json:"vcpu_count"`
	MemSizeMiB      int    `json:"mem_size_mib"`
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
	RootfsDrivePath string `json:"rootfs_drive_path"`
	// In attach order: the first is /dev/vdb.
	VolumeDrives      []volumeDrive `json:"volume_drives,omitempty"`
	GuestMAC          string        `json:"guest_mac"`
	GuestIP           string        `json:"guest_ip"`
	HostTapDeviceName string        `json:"host_tap_device_name"`
	DaemonPort        int           `json:"daemon_port"`
}

// bootParamsPath resolves the sidecar from the golden snapshot's directory,
// which is the --out directory the create script writes all three files into.
func bootParamsPath(cfg Config) string {
	return filepath.Join(filepath.Dir(cfg.SnapshotMemPath), bootParamsFileName)
}

func loadBootParams(path string) (*bootParams, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // Every non-test caller passes bootParamsPath, which is in the operator-set snapshot directory.
	if err != nil {
		return nil, fmt.Errorf("read golden snapshot boot parameters: %w", err)
	}
	var params bootParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("parse golden snapshot boot parameters %s: %w", path, err)
	}
	if err := params.validate(); err != nil {
		return nil, fmt.Errorf("golden snapshot boot parameters %s: %w", path, err)
	}
	return &params, nil
}

func (p *bootParams) validate() error {
	if p.SchemaVersion != bootParamsSchemaVersion && p.SchemaVersion != bootParamsSchemaNoVolumeDrives {
		return fmt.Errorf("unsupported schema_version %d, want %d; rebuild the golden snapshot with this release's create-golden-snapshot.sh", p.SchemaVersion, bootParamsSchemaVersion)
	}
	if p.VCPUCount <= 0 {
		return fmt.Errorf("vcpu_count must be positive, got %d", p.VCPUCount)
	}
	if p.MemSizeMiB <= 0 {
		return fmt.Errorf("mem_size_mib must be positive, got %d", p.MemSizeMiB)
	}
	if err := validateJailPath("kernel_image_path", p.KernelImagePath); err != nil {
		return err
	}
	if err := validateJailPath("rootfs_drive_path", p.RootfsDrivePath); err != nil {
		return err
	}
	if err := p.validateVolumeDrives(); err != nil {
		return err
	}
	if strings.TrimSpace(p.BootArgs) == "" {
		return fmt.Errorf("boot_args must not be empty")
	}
	if _, err := p.guestGateway(); err != nil {
		return err
	}
	if net.ParseIP(p.GuestIP) == nil {
		return fmt.Errorf("guest_ip must be an IP address, got %q", p.GuestIP)
	}
	if _, err := net.ParseMAC(p.GuestMAC); err != nil {
		return fmt.Errorf("guest_mac must be a MAC address, got %q", p.GuestMAC)
	}
	if strings.TrimSpace(p.HostTapDeviceName) == "" {
		return fmt.Errorf("host_tap_device_name must not be empty")
	}
	if p.DaemonPort <= 0 || p.DaemonPort > 65535 {
		return fmt.Errorf("daemon_port must be between 1 and 65535, got %d", p.DaemonPort)
	}
	return nil
}

// validateVolumeDrives accepts only what the create script writes, vol<index> at
// /vol<index>.img in order: the ids end up in Firecracker API paths and the paths
// in the jail root.
func (p *bootParams) validateVolumeDrives() error {
	if len(p.VolumeDrives) == 0 {
		return nil
	}
	if p.SchemaVersion == bootParamsSchemaNoVolumeDrives {
		return fmt.Errorf("volume_drives needs schema_version %d, got %d", bootParamsSchemaVersion, p.SchemaVersion)
	}
	if len(p.VolumeDrives) > volume.MaxDrives {
		return fmt.Errorf("volume_drives has %d drives, Firecracker takes at most %d next to the rootfs and the NIC", len(p.VolumeDrives), volume.MaxDrives)
	}
	for index, drive := range p.VolumeDrives {
		if want := fmt.Sprintf("vol%d", index); drive.DriveID != want {
			return fmt.Errorf("volume_drives[%d] drive_id must be %q, got %q", index, want, drive.DriveID)
		}
		if want := fmt.Sprintf("/vol%d.img", index); drive.Path != want {
			return fmt.Errorf("volume_drives[%d] path must be %q, got %q", index, want, drive.Path)
		}
		if drive.Path == p.RootfsDrivePath || drive.Path == p.KernelImagePath {
			return fmt.Errorf("volume_drives[%d] path %q is also the rootfs or kernel path", index, drive.Path)
		}
	}
	return nil
}

// validateJailPath accepts the paths the sidecar records for Firecracker to open
// inside the jail. Each is also where prepareJail bind-mounts the asset, so one
// that climbs out of the jail root would mount a sandbox's rootfs, or the kernel
// every sandbox on the host shares, at a path of the sidecar's choosing. Required
// clean rather than repaired, because a sidecar that needs repairing does not
// describe the snapshot the runner is about to restore.
func validateJailPath(field, path string) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%s must be an absolute jail path, got %q", field, path)
	}
	if filepath.Clean(path) != path {
		return fmt.Errorf("%s must be an absolute jail path with no . or .. segments, got %q", field, path)
	}
	return nil
}

// guestGateway returns the default gateway the guest was booted with, taken
// from the kernel ip= parameter
// (ip=<client>:<server>:<gateway>:<netmask>:<hostname>:<device>:<autoconf>).
// The guest applied it while booting, so it is part of the snapshotted routing
// table and cannot be re-pointed at restore.
func (p *bootParams) guestGateway() (net.IP, error) {
	for arg := range strings.FieldsSeq(p.BootArgs) {
		spec, found := strings.CutPrefix(arg, "ip=")
		if !found {
			continue
		}
		fields := strings.Split(spec, ":")
		if len(fields) < 3 {
			return nil, fmt.Errorf("boot_args %q has no gateway field", arg)
		}
		gateway := net.ParseIP(fields[2])
		if gateway == nil {
			return nil, fmt.Errorf("boot_args gateway must be an IP address, got %q", fields[2])
		}
		return gateway, nil
	}
	return nil, fmt.Errorf("boot_args must configure the guest network with an ip= parameter, got %q", p.BootArgs)
}

// matchesConfig rejects runner settings the snapshot cannot honour. Each of
// these is baked into the guest or its restored device model, so a mismatch is
// not a degraded sandbox but one that never answers: the host proxy dials an
// address or port nothing listens on, or Firecracker cannot attach the NIC the
// snapshot expects. Failing admission turns that into one clear startup error
// instead of every sandbox on the runner timing out.
//
// The gateway is the quietest of the four. A tap address in the snapshot's
// subnet still lets the proxy reach the guest, so the admission canary passes,
// but the guest routes egress to a host address nobody answers for and every
// sandbox on the runner comes up without a route off the tap.
func (p *bootParams) matchesConfig(cfg Config) error {
	gateway, err := p.guestGateway()
	if err != nil {
		return err
	}
	hostTapIP, _, err := net.ParseCIDR(cfg.HostTapIPCIDR)
	if err != nil {
		return fmt.Errorf("SANDBOX_RUNNER_FIRECRACKER_HOST_TAP_IP_CIDR must be CIDR notation, got %q: %w", cfg.HostTapIPCIDR, err)
	}

	mismatches := make([]string, 0, 4)
	if p.GuestIP != cfg.GuestIP {
		mismatches = append(mismatches, fmt.Sprintf("guest_ip %q != SANDBOX_RUNNER_FIRECRACKER_GUEST_IP %q", p.GuestIP, cfg.GuestIP))
	}
	if !gateway.Equal(hostTapIP) {
		mismatches = append(mismatches, fmt.Sprintf("boot_args gateway %s != host address in SANDBOX_RUNNER_FIRECRACKER_HOST_TAP_IP_CIDR %q", gateway, cfg.HostTapIPCIDR))
	}
	if p.HostTapDeviceName != cfg.HostTapDeviceName {
		mismatches = append(mismatches, fmt.Sprintf("host_tap_device_name %q != SANDBOX_RUNNER_FIRECRACKER_HOST_TAP_DEVICE_NAME %q", p.HostTapDeviceName, cfg.HostTapDeviceName))
	}
	if p.DaemonPort != cfg.DaemonPort {
		mismatches = append(mismatches, fmt.Sprintf("daemon_port %d != SANDBOX_RUNNER_FIRECRACKER_DAEMON_PORT %d", p.DaemonPort, cfg.DaemonPort))
	}
	if cfg.SnapshotGuestMemMiB != 0 && int64(p.MemSizeMiB) != cfg.SnapshotGuestMemMiB {
		mismatches = append(mismatches, fmt.Sprintf("mem_size_mib %d != %d, the maximum memory plus %d MiB; the maximum memory changed, so remove this snapshot and restart", p.MemSizeMiB, cfg.SnapshotGuestMemMiB, codeGuestOverheadMiB))
	}
	if len(mismatches) == 0 {
		return nil
	}
	return fmt.Errorf("golden snapshot was built with settings the runner contradicts (%s); rebuild the snapshot or align the runner configuration", strings.Join(mismatches, "; "))
}
