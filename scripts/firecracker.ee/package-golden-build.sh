#!/usr/bin/env bash
# Packages the Firecracker golden-build scripts and manifest for GitHub Release assets.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VERSION=""
OUTPUT=""

usage() {
	cat >&2 <<EOF
Usage: $0 --version VERSION [--output PATH]

Packages firecracker-golden-build scripts into a tarball for GitHub Release assets.
Default output: dist/firecracker-golden-build-VERSION.tar.gz
EOF
}

while [[ $# -gt 0 ]]; do
	case "$1" in
	--version)
		VERSION="$2"
		shift 2
		;;
	--output)
		OUTPUT="$2"
		shift 2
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

if [[ -z "$VERSION" ]]; then
	echo "--version is required" >&2
	usage
	exit 1
fi

if [[ -z "$OUTPUT" ]]; then
	OUTPUT="${ROOT}/dist/firecracker-golden-build-${VERSION}.tar.gz"
fi

# Prints the repository and the tag of an image ref, separated by a space. The
# tag is empty for a digest ref and for a ref without a tag. Fails when the
# digest is not a full sha256.
image_ref_parts() {
	local name=$1 ref=$2
	if [[ "$ref" == *@* ]]; then
		# A digest ref is what the release workflows pass; anything after @ that is not
		# a full sha256 (an empty digest from a failed lookup, say) must not be packaged.
		if [[ ! "${ref##*@}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
			echo "ERROR: ${name} digest must be sha256:<64 hex>: ${ref}" >&2
			return 1
		fi
		echo "${ref%@*}"
	elif [[ "${ref##*/}" == *:* ]]; then
		echo "${ref%:*} ${ref##*:}"
	else
		echo "$ref"
	fi
}

RELEASE_VERSION="$(tr -d '[:space:]' <"${ROOT}/VERSION")"
SANDBOX_IMAGE_REPOSITORY="${SANDBOX_IMAGE_REPOSITORY:-n8nio/n8n-sandbox-service-sandbox}"
SANDBOX_IMAGE_TAG="${SANDBOX_IMAGE_TAG:-${RELEASE_VERSION}}"
SANDBOX_IMAGE_REF="${SANDBOX_IMAGE_REF:-${SANDBOX_IMAGE_REPOSITORY}:${SANDBOX_IMAGE_TAG}}"
CODE_BASE_IMAGE_REF="${CODE_BASE_IMAGE_REF:-n8nio/n8n-sandbox-service-code-base:${RELEASE_VERSION}}"
# Manifest repository/tag must describe the same image as ref (the pin consumers pull).
sandbox_image_parts="$(image_ref_parts SANDBOX_IMAGE_REF "$SANDBOX_IMAGE_REF")"
read -r SANDBOX_IMAGE_REPOSITORY SANDBOX_IMAGE_TAG <<<"$sandbox_image_parts"
code_base_image_parts="$(image_ref_parts CODE_BASE_IMAGE_REF "$CODE_BASE_IMAGE_REF")"
read -r CODE_BASE_IMAGE_REPOSITORY CODE_BASE_IMAGE_TAG <<<"$code_base_image_parts"
GIT_SHA="$(git -C "$ROOT" rev-parse HEAD)"
GIT_SHA_SHORT="$(git -C "$ROOT" rev-parse --short HEAD)"
GIT_REF="$(git -C "$ROOT" rev-parse --abbrev-ref HEAD 2>/dev/null || true)"
if [[ "$GIT_REF" == "HEAD" ]]; then
	GIT_REF="$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo "$GIT_SHA_SHORT")"
fi

FC_SCRIPTS="${ROOT}/scripts/firecracker.ee"
# Guarded by BASH_SOURCE, so this only defines variables and functions. It
# resolves FIRECRACKER_VERSION (env or the pin) for the manifest.
# shellcheck source=scripts/firecracker.ee/firecracker-release.sh
source "${FC_SCRIPTS}/firecracker-release.sh"
FIRECRACKER_ROOTFS_SIZE_MB="${FIRECRACKER_ROOTFS_SIZE_MB:-2048}"
PACKAGED_AT="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT

BUNDLE="${WORKDIR}/firecracker-golden-build"
mkdir -p "${BUNDLE}/scripts" "${BUNDLE}/bin"

cp "${FC_SCRIPTS}/golden-build-README.md" "${BUNDLE}/README.md"
install -m 0755 "${FC_SCRIPTS}/create-golden-snapshot.sh" "${BUNDLE}/scripts/"
install -m 0755 "${FC_SCRIPTS}/build-rootfs-template.sh" "${BUNDLE}/scripts/"
install -m 0755 "${FC_SCRIPTS}/configure-host-nat.sh" "${BUNDLE}/scripts/"
install -m 0755 "${FC_SCRIPTS}/install-runner-host.sh" "${BUNDLE}/scripts/"
install -m 0755 "${FC_SCRIPTS}/firecracker-release.sh" "${BUNDLE}/scripts/"
install -m 0755 "${FC_SCRIPTS}/firecracker-ci-assets.sh" "${BUNDLE}/scripts/"
install -m 0755 "${FC_SCRIPTS}/setup-firecracker-e2e-vm.sh" "${BUNDLE}/scripts/"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "${BUNDLE}/bin/sandbox-daemon" "${ROOT}/cmd/daemon"
chmod 0755 "${BUNDLE}/bin/sandbox-daemon"
DAEMON_SHA256="$(sha256sum "${BUNDLE}/bin/sandbox-daemon" | awk '{print $1}')"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "${BUNDLE}/bin/code-daemon" "${ROOT}/cmd/code-daemon"
chmod 0755 "${BUNDLE}/bin/code-daemon"
CODE_DAEMON_SHA256="$(sha256sum "${BUNDLE}/bin/code-daemon" | awk '{print $1}')"
# Read back from the binary, so the manifest names the Go that built it:
# "go version FILE" prints "FILE: go1.N.P".
GO_VERSION="$(go version "${BUNDLE}/bin/sandbox-daemon")"
GO_VERSION="${GO_VERSION##*: go}"
if [[ ! "$GO_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
	echo "ERROR: bin/sandbox-daemon was not built by a Go release: ${GO_VERSION}" >&2
	exit 1
fi

cat >"${BUNDLE}/MANIFEST.json" <<EOF
{
  "schema_version": 3,
  "version": "${RELEASE_VERSION}",
  "bundle_version": "${VERSION}",
  "git_sha": "${GIT_SHA}",
  "git_sha_short": "${GIT_SHA_SHORT}",
  "git_ref": "${GIT_REF}",
  "packaged_at": "${PACKAGED_AT}",
  "firecracker_version": "${FIRECRACKER_VERSION}",
  "go_version": "${GO_VERSION}",
  "firecracker_rootfs_size_mb": "${FIRECRACKER_ROOTFS_SIZE_MB}",
  "sandbox_image": {
    "repository": "${SANDBOX_IMAGE_REPOSITORY}",
    "tag": "${SANDBOX_IMAGE_TAG}",
    "ref": "${SANDBOX_IMAGE_REF}"
  },
  "code_base_image": {
    "repository": "${CODE_BASE_IMAGE_REPOSITORY}",
    "tag": "${CODE_BASE_IMAGE_TAG}",
    "ref": "${CODE_BASE_IMAGE_REF}"
  },
  "entrypoints": {
    "install_runner_host": "scripts/install-runner-host.sh",
    "firecracker_ci_assets": "scripts/firecracker-ci-assets.sh",
    "build_rootfs_template": "scripts/build-rootfs-template.sh",
    "create_snapshot": "scripts/create-golden-snapshot.sh",
    "configure_host_nat": "scripts/configure-host-nat.sh"
  },
  "binaries": {
    "sandbox-daemon": {
      "path": "bin/sandbox-daemon",
      "sha256": "${DAEMON_SHA256}"
    },
    "code-daemon": {
      "path": "bin/code-daemon",
      "sha256": "${CODE_DAEMON_SHA256}"
    }
  },
  "assets": [
    "README.md",
    "MANIFEST.json",
    "scripts/install-runner-host.sh",
    "scripts/firecracker-release.sh",
    "scripts/firecracker-ci-assets.sh",
    "scripts/build-rootfs-template.sh",
    "scripts/configure-host-nat.sh",
    "scripts/create-golden-snapshot.sh",
    "scripts/setup-firecracker-e2e-vm.sh",
    "bin/sandbox-daemon",
    "bin/code-daemon"
  ]
}
EOF

mkdir -p "$(dirname "$OUTPUT")"
tar -C "$WORKDIR" -czf "$OUTPUT" firecracker-golden-build

echo "Wrote ${OUTPUT}"
