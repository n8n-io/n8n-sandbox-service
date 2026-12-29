#!/usr/bin/env bash
# Installs generic Firecracker runner host prerequisites on Linux amd64.
#
# Out of scope: registry pulls, runner/daemon binaries, golden-build bundle
# install, systemd units, secrets.
#
# Intended callers: e2e VM setup (setup-firecracker-e2e-vm.sh) and first boot of
# a runner host after bundle install.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

JAILER_TMPFS_SIZE="${JAILER_TMPFS_SIZE:-8G}"
FIRECRACKER_CI_ASSETS_DIR="${FIRECRACKER_CI_ASSETS_DIR:-/srv/firecracker/ci-assets}"
DOWNLOAD_FIRECRACKER_CI_ASSETS="${DOWNLOAD_FIRECRACKER_CI_ASSETS:-0}"
CONFIGURE_HOST_NAT_SCRIPT="${CONFIGURE_HOST_NAT_SCRIPT:-${SCRIPT_DIR}/configure-host-nat.sh}"
FIRECRACKER_CI_ASSETS_BIN="${FIRECRACKER_CI_ASSETS_BIN:-${SCRIPT_DIR}/firecracker-ci-assets.sh}"
FIRECRACKER_RELEASE_BIN="${FIRECRACKER_RELEASE_BIN:-${SCRIPT_DIR}/firecracker-release.sh}"

SKIP_PACKAGES=0
SKIP_FIRECRACKER=0
PERSIST_NESTED_KVM_CONF_ONLY=0

usage() {
	cat >&2 <<EOF
Usage: $0 [options]

Install host packages, Firecracker binaries, runtime directories, persistent IP
forwarding, and NAT/FORWARD rules for sandbox netns egress. It also disables
nested KVM (a modprobe conf and an initramfs update). It exits 3 when the loaded
kvm module still has nested on: reboot, then run it again.

Options:
  --skip-packages           Skip apt package install
  --skip-firecracker        Skip Firecracker/jailer install
  --download-ci-assets      Download the Firecracker CI vmlinux pinned in firecracker-ci-assets.sh into FIRECRACKER_CI_ASSETS_DIR
  --persist-nested-kvm-conf Only write the nested=0 modprobe conf and update the initramfs, then exit
  -h, --help                Show this help

Environment:
  FIRECRACKER_VERSION           Firecracker release tag (default: pinned in firecracker-release.sh)
  FIRECRACKER_TARBALL_SHA256    Required when FIRECRACKER_VERSION is not the pinned default
  JAILER_TMPFS_SIZE             tmpfs size for /srv/jailer (default: 8G)
  FIRECRACKER_CI_ASSETS_DIR     CI asset directory (default: /srv/firecracker/ci-assets)
  DOWNLOAD_FIRECRACKER_CI_ASSETS  Set to 1 to download CI assets (same as flag)
  CONFIGURE_HOST_NAT_SCRIPT     Path to configure-host-nat.sh
  FIRECRACKER_CI_ASSETS_BIN     Path to firecracker-ci-assets.sh
  FIRECRACKER_RELEASE_BIN       Path to firecracker-release.sh
EOF
}

require_root() {
	if [[ "$(id -u)" -ne 0 ]]; then
		echo "ERROR: $0 must run as root" >&2
		exit 1
	fi
}

install_host_packages() {
	echo "==> Installing host packages..."
	apt-get update -qq
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
		binutils \
		ca-certificates \
		curl \
		e2fsprogs \
		file \
		gzip \
		iproute2 \
		iptables \
		jq \
		make \
		openssl \
		sudo \
		tar \
		util-linux
}

prepare_firecracker_dirs() {
	echo "==> Preparing Firecracker directories..."
	install -d -m 0755 \
		/opt/n8n-sandbox/bin \
		/var/lib/n8n-sandbox \
		/var/sandboxes \
		/srv/firecracker/template \
		/srv/firecracker/snapshots \
		/srv/firecracker/ci-assets \
		/srv/jailer
}

configure_persistent_ip_forward() {
	echo "==> Enabling persistent host IP forwarding..."
	cat >/etc/sysctl.d/99-n8n-sandbox-firecracker.conf <<'EOF'
net.ipv4.ip_forward = 1
EOF
	sysctl --system >/dev/null
}

KVM_MODPROBE_CONF=/etc/modprobe.d/n8n-sandbox-kvm.conf
# Exit 3: conf written but loaded module still has nested on — reboot, then re-run.
EXIT_REBOOT_REQUIRED=3

configure_nested_kvm_disabled() {
	echo "==> Disabling nested KVM..."
	if ! command -v update-initramfs >/dev/null 2>&1; then
		echo "ERROR: update-initramfs not found; needed so nested=0 survives a reboot when kvm loads from the initramfs." >&2
		exit 1
	fi
	cat >"$KVM_MODPROBE_CONF" <<'EOF'
options kvm_intel nested=0
options kvm_amd nested=0
EOF
	update-initramfs -u
}

# Require nested=N|0; exit 3 for Y|1 (reboot), else 1 if missing/unexpected.
check_nested_kvm_disabled() {
	local vendor value found=0
	for vendor in kvm_intel kvm_amd; do
		if [[ ! -r "/sys/module/${vendor}/parameters/nested" ]]; then
			continue
		fi
		found=1
		value="$(cat "/sys/module/${vendor}/parameters/nested")"
		if [[ "$value" =~ ^(N|0)$ ]]; then
			continue
		fi
		echo "ERROR: nested virtualization is not off on ${vendor} (nested=${value}); it must be N or 0 so sandboxes cannot run a hypervisor." >&2
		if [[ "$value" =~ ^(Y|1)$ ]]; then
			echo "${KVM_MODPROBE_CONF} is written; reboot required, then re-run this script." >&2
			exit "$EXIT_REBOOT_REQUIRED"
		fi
		exit 1
	done
	if [[ "$found" -eq 0 ]]; then
		echo "ERROR: neither kvm_intel nor kvm_amd is loaded; cannot verify nested virtualization is off." >&2
		exit 1
	fi
}

configure_host_nat() {
	if [[ ! -x "$CONFIGURE_HOST_NAT_SCRIPT" ]]; then
		echo "ERROR: missing configure-host-nat script: ${CONFIGURE_HOST_NAT_SCRIPT}" >&2
		exit 1
	fi
	echo "==> Configuring host NAT and FORWARD rules..."
	"$CONFIGURE_HOST_NAT_SCRIPT"
}

prepare_runtime_dirs() {
	echo "==> Preparing Firecracker cgroups and jailer mount..."
	mkdir -p /sys/fs/cgroup/firecracker
	if ! mountpoint -q /srv/jailer; then
		mount -t tmpfs -o "rw,nosuid,mode=0755,size=${JAILER_TMPFS_SIZE}" tmpfs /srv/jailer
	fi
	# Every sandbox is cloned from these. Earlier releases gave them to uid 1000.
	# Keep this order: first the directories, then the files in them.
	install -d -m 0755 -o root -g root /srv/firecracker/template /srv/firecracker/snapshots
	chown -R root:root /srv/firecracker/snapshots
	local rootfs=/srv/firecracker/template/rootfs.ext4
	if [[ -L "$rootfs" ]]; then
		echo "WARNING: ${rootfs} is a link; its owner and mode are not changed. Rebuild the template." >&2
	elif [[ -f "$rootfs" ]]; then
		chown root:root "$rootfs"
		chmod 0644 "$rootfs"
	fi
}

download_ci_assets() {
	if [[ ! -x "$FIRECRACKER_CI_ASSETS_BIN" ]]; then
		echo "ERROR: missing firecracker-ci-assets script: ${FIRECRACKER_CI_ASSETS_BIN}" >&2
		exit 1
	fi
	echo "==> Downloading Firecracker CI assets for image bake..."
	"$FIRECRACKER_CI_ASSETS_BIN" download "$FIRECRACKER_CI_ASSETS_DIR"
	"$FIRECRACKER_CI_ASSETS_BIN" verify "$FIRECRACKER_CI_ASSETS_DIR"
}

while [[ $# -gt 0 ]]; do
	case "$1" in
	--skip-packages)
		SKIP_PACKAGES=1
		shift
		;;
	--skip-firecracker)
		SKIP_FIRECRACKER=1
		shift
		;;
	--download-ci-assets)
		DOWNLOAD_FIRECRACKER_CI_ASSETS=1
		shift
		;;
	--persist-nested-kvm-conf)
		PERSIST_NESTED_KVM_CONF_ONLY=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "unknown argument: $1" >&2
		usage
		exit 1
		;;
	esac
done

require_root

if [[ "$(uname -m)" != "x86_64" ]]; then
	echo "ERROR: Firecracker runner host setup supports amd64/x86_64 only; got $(uname -m)" >&2
	exit 1
fi

if [[ "$PERSIST_NESTED_KVM_CONF_ONLY" -eq 1 ]]; then
	configure_nested_kvm_disabled
	exit 0
fi

if [[ "$SKIP_PACKAGES" -eq 0 ]]; then
	install_host_packages
fi

if [[ "$SKIP_FIRECRACKER" -eq 0 ]]; then
	if [[ ! -f "$FIRECRACKER_RELEASE_BIN" ]]; then
		echo "ERROR: missing firecracker-release script: ${FIRECRACKER_RELEASE_BIN}" >&2
		exit 1
	fi
	# Guarded by BASH_SOURCE, so this only defines variables and functions. It
	# resolves FIRECRACKER_VERSION / FIRECRACKER_TARBALL_SHA256 (env or the pin).
	# shellcheck source=scripts/firecracker.ee/firecracker-release.sh
	source "$FIRECRACKER_RELEASE_BIN"
	firecracker_release_install /opt/firecracker/bin
fi

prepare_firecracker_dirs
configure_persistent_ip_forward
configure_nested_kvm_disabled
check_nested_kvm_disabled
configure_host_nat
prepare_runtime_dirs

if [[ "$DOWNLOAD_FIRECRACKER_CI_ASSETS" == "1" ]]; then
	download_ci_assets
fi

echo "==> Firecracker runner host prerequisites installed"
