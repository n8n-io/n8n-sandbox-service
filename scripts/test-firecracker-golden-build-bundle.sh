#!/usr/bin/env bash
# CI self-test for the Firecracker golden-build bundle v3 scripts.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BUILD_SCRIPT="${ROOT}/scripts/firecracker.ee/build-rootfs-template.sh"
SANDBOX_IMAGE="${SANDBOX_IMAGE:-n8n-sandbox:golden-build-self-test}"
CODE_BASE_IMAGE="${CODE_BASE_IMAGE:-n8n-code-base:golden-build-self-test}"
FIRECRACKER_ROOTFS_SIZE_MB="${FIRECRACKER_ROOTFS_SIZE_MB:-2048}"

if [[ "$(uname -m)" != "x86_64" ]]; then
	echo "golden-build bundle self-test requires linux/amd64; got $(uname -m)" >&2
	exit 1
fi

for cmd in curl docker mkfs.ext4 truncate debugfs jq go; do
	if ! command -v "$cmd" >/dev/null 2>&1; then
		echo "missing required command: $cmd" >&2
		exit 1
	fi
done

maybe_sudo() {
	if [[ "$(id -u)" -eq 0 ]]; then
		"$@"
	else
		sudo "$@"
	fi
}

# Fails unless a path in an ext4 image has the owner and the mode given.
# debugfs prints "Mode:  0700" and "User:  1000   Group:  1000" (spacing varies).
expect_inode() {
	local image=$1 path=$2 owner=$3 mode=$4 info
	info="$(debugfs -R "stat ${path}" "$image" 2>/dev/null || true)"
	if ! grep -Eq "User:[[:space:]]+${owner%:*}[[:space:]]+Group:[[:space:]]+${owner#*:}[[:space:]]" <<<"$info" ||
		! grep -Eq "Mode:[[:space:]]+${mode}[[:space:]]" <<<"$info"; then
		echo "ERROR: ${path} in ${image##*/} must be ${owner} with mode ${mode}" >&2
		printf '%s\n' "$info" >&2
		exit 1
	fi
}

# Fails unless the image pin of a manifest is the repository and the tag or
# digest given.
expect_image_pin() {
	local manifest_json=$1 key=$2 repository=$3 tag=$4 ref=$5 got want
	got="$(jq -c ".${key}" <<<"$manifest_json")"
	want="$(jq -cn --arg repository "$repository" --arg tag "$tag" --arg ref "$ref" \
		'{repository: $repository, tag: $tag, ref: $ref}')"
	if [[ "$got" != "$want" ]]; then
		echo "ERROR: MANIFEST.json ${key}: want ${want}, got ${got}" >&2
		exit 1
	fi
}

work="$(mktemp -d)"
template_dir="${work}/template"
code_template_dir="${work}/code-template"
# build-rootfs-template.sh writes TEMPLATE_DIR as root, so cleanup must escalate
# when the CI runner is a different uid.
trap 'maybe_sudo rm -rf "$work"' EXIT

echo "==> Building sandbox image ${SANDBOX_IMAGE} from Dockerfile.sandbox..."
docker build -f "${ROOT}/Dockerfile.sandbox" -t "$SANDBOX_IMAGE" "$ROOT"

echo "==> Running build-rootfs-template.sh with the pinned CI kernel..."
SANDBOX_IMAGE="$SANDBOX_IMAGE" \
	FIRECRACKER_ROOTFS_SIZE_MB="$FIRECRACKER_ROOTFS_SIZE_MB" \
	TEMPLATE_DIR="$template_dir" \
	bash "$BUILD_SCRIPT"

for path in "${template_dir}/vmlinux" "${template_dir}/rootfs.ext4"; do
	if [[ ! -f "$path" ]]; then
		echo "ERROR: expected output missing: $path" >&2
		exit 1
	fi
done

# Every jail shares the kernel, so the jailer uid 1000 must not be able to write it.
kernel_perms="$(stat -c '%u:%g %a' "${template_dir}/vmlinux")"
if [[ "$kernel_perms" != "0:0 444" ]]; then
	echo "ERROR: template vmlinux must be root-owned with mode 0444; got ${kernel_perms}" >&2
	exit 1
fi

resolv="$(debugfs -R 'cat /etc/resolv.conf' "${template_dir}/rootfs.ext4" 2>/dev/null || true)"
if ! grep -q 'nameserver 8.8.8.8' <<<"$resolv" || ! grep -q 'nameserver 1.1.1.1' <<<"$resolv"; then
	echo "ERROR: rootfs.ext4 /etc/resolv.conf missing seeded nameservers" >&2
	printf '%s\n' "$resolv" >&2
	exit 1
fi

workspace="$(debugfs -R 'stat /home/user/workspace/package.json' "${template_dir}/rootfs.ext4" 2>/dev/null || true)"
if [[ -z "$workspace" ]] || grep -qi 'No such file' <<<"$workspace"; then
	echo "ERROR: rootfs.ext4 missing sandbox workspace package.json" >&2
	printf '%s\n' "$workspace" >&2
	exit 1
fi
# debugfs prints "User:  1000   Group:  1000" (spacing varies).
if ! grep -Eq 'User:[[:space:]]*1000[[:space:]]+Group:[[:space:]]*1000' <<<"$workspace"; then
	echo "ERROR: /home/user/workspace/package.json must be owned by 1000:1000 (daemon drops privileges)" >&2
	printf '%s\n' "$workspace" >&2
	exit 1
fi

echo "==> Building code base image ${CODE_BASE_IMAGE} from Dockerfile.code-base..."
docker build -f "${ROOT}/Dockerfile.code-base" -t "$CODE_BASE_IMAGE" "$ROOT"

echo "==> Running build-rootfs-template.sh on the code base image..."
FIRECRACKER_CI_VMLINUX="${template_dir}/vmlinux" \
	SANDBOX_IMAGE="$CODE_BASE_IMAGE" \
	FIRECRACKER_ROOTFS_SIZE_MB="$FIRECRACKER_ROOTFS_SIZE_MB" \
	TEMPLATE_DIR="$code_template_dir" \
	bash "$BUILD_SCRIPT"

code_rootfs="${code_template_dir}/rootfs.ext4"
expect_inode "$code_rootfs" /usr/local/bin/code-daemon 0:0 0755
# The code daemon runs as uid 1000 and writes the task files to /work.
expect_inode "$code_rootfs" /work 1000:1000 0700
expect_inode "$code_rootfs" /home/user 1000:1000 0755
expect_inode "$code_rootfs" /mnt/code-runtime 0:0 0755

echo "==> Refusing an image whose /work is a symlink..."
canary="${work}/host-canary"
install -d -m 0755 "$canary"
canary_before="$(stat -c '%u:%g %a' "$canary")"
printf 'FROM %s\nUSER 0:0\nRUN rmdir /work && ln -s %s /work\n' "$CODE_BASE_IMAGE" "$canary" |
	docker build -q -t "${CODE_BASE_IMAGE}-symlinked-work" - >/dev/null
if symlink_error="$(FIRECRACKER_CI_VMLINUX="${template_dir}/vmlinux" \
	SANDBOX_IMAGE="${CODE_BASE_IMAGE}-symlinked-work" \
	TEMPLATE_DIR="${work}/symlinked-work-template" \
	bash "$BUILD_SCRIPT" 2>&1)"; then
	echo "ERROR: build-rootfs-template.sh accepted an image whose /work is a symlink" >&2
	exit 1
fi
if ! grep -q '/work in the image is a symlink' <<<"$symlink_error"; then
	echo "ERROR: build-rootfs-template.sh failed on a symlinked /work for another reason:" >&2
	printf '%s\n' "$symlink_error" >&2
	exit 1
fi
if [[ "$(stat -c '%u:%g %a' "$canary")" != "$canary_before" ]]; then
	echo "ERROR: build-rootfs-template.sh changed the host directory that /work points to" >&2
	exit 1
fi

echo "==> Packaging golden-build bundle..."
bundle_tar="${work}/bundle.tar.gz"
FIRECRACKER_ROOTFS_SIZE_MB="$FIRECRACKER_ROOTFS_SIZE_MB" \
	bash "${ROOT}/scripts/firecracker.ee/package-golden-build.sh" \
	--version "ci-self-test" \
	--output "$bundle_tar"

bundle_dir="${work}/unpacked/firecracker-golden-build"
mkdir -p "$(dirname "$bundle_dir")"
tar -C "${work}/unpacked" -xzf "$bundle_tar"

manifest="${bundle_dir}/MANIFEST.json"
if [[ "$(jq -r .schema_version "$manifest")" != "3" ]]; then
	echo "ERROR: expected MANIFEST.json schema_version 3" >&2
	exit 1
fi
release_version="$(tr -d '[:space:]' <"${ROOT}/VERSION")"
if [[ "$(jq -r .version "$manifest")" != "$release_version" ]]; then
	echo "ERROR: MANIFEST.json version does not match VERSION (${release_version})" >&2
	exit 1
fi
sandbox_ref="$(jq -r .sandbox_image.ref "$manifest")"
sandbox_repo="$(jq -r .sandbox_image.repository "$manifest")"
sandbox_tag="$(jq -r .sandbox_image.tag "$manifest")"
if [[ "$sandbox_ref" == "null" || -z "$sandbox_ref" ]]; then
	echo "ERROR: MANIFEST.json missing sandbox_image.ref" >&2
	exit 1
fi
if [[ -n "$sandbox_tag" ]]; then
	# Default pin: one version ties the images together, so the sandbox tag is the
	# release version. Callers that pin another registry, tag, or digest override the ref.
	if [[ "$sandbox_tag" != "$release_version" ]]; then
		echo "ERROR: default sandbox_image.tag (${sandbox_tag}) must equal the release version (${release_version})" >&2
		exit 1
	fi
	if [[ "$sandbox_ref" != "${sandbox_repo}:${sandbox_tag}" ]]; then
		echo "ERROR: sandbox_image.ref does not match repository:tag (${sandbox_repo}:${sandbox_tag} vs ${sandbox_ref})" >&2
		exit 1
	fi
elif [[ "$sandbox_ref" != "$sandbox_repo" && "$sandbox_ref" != "${sandbox_repo}@"* ]]; then
	echo "ERROR: sandbox_image.ref does not match repository (${sandbox_repo} vs ${sandbox_ref})" >&2
	exit 1
fi
if [[ "$(jq -r .firecracker_rootfs_size_mb "$manifest")" != "$FIRECRACKER_ROOTFS_SIZE_MB" ]]; then
	echo "ERROR: expected firecracker_rootfs_size_mb ${FIRECRACKER_ROOTFS_SIZE_MB}" >&2
	exit 1
fi
# Default pin: the code base image of the release version.
code_base_repository=n8nio/n8n-sandbox-service-code-base
expect_image_pin "$(cat "$manifest")" code_base_image "$code_base_repository" \
	"$release_version" "${code_base_repository}:${release_version}"

echo "==> Packaging golden-build bundle with digest pins..."
digest="sha256:$(printf '%064d' 0)"
sandbox_repository=ghcr.io/n8n-io/n8n-sandbox-service-sandbox-dev
code_base_repository=ghcr.io/n8n-io/n8n-sandbox-service-code-base-dev
FIRECRACKER_ROOTFS_SIZE_MB="$FIRECRACKER_ROOTFS_SIZE_MB" \
	SANDBOX_IMAGE_REF="${sandbox_repository}@${digest}" \
	CODE_BASE_IMAGE_REF="${code_base_repository}@${digest}" \
	bash "${ROOT}/scripts/firecracker.ee/package-golden-build.sh" \
	--version "ci-self-test-digest" \
	--output "${work}/bundle-digest.tar.gz"
digest_manifest="$(tar -xzOf "${work}/bundle-digest.tar.gz" firecracker-golden-build/MANIFEST.json)"
expect_image_pin "$digest_manifest" sandbox_image "$sandbox_repository" "" "${sandbox_repository}@${digest}"
expect_image_pin "$digest_manifest" code_base_image "$code_base_repository" "" "${code_base_repository}@${digest}"

# An empty digest from a failed lookup must not be packaged.
if bad_digest_error="$(CODE_BASE_IMAGE_REF="${code_base_repository}@" \
	bash "${ROOT}/scripts/firecracker.ee/package-golden-build.sh" \
	--version "ci-self-test-bad-digest" \
	--output "${work}/bundle-bad-digest.tar.gz" 2>&1)"; then
	echo "ERROR: packaging accepted a code base image ref without a digest" >&2
	exit 1
fi
if ! grep -q 'CODE_BASE_IMAGE_REF digest must be' <<<"$bad_digest_error"; then
	echo "ERROR: packaging failed on a code base image ref without a digest, for another reason:" >&2
	printf '%s\n' "$bad_digest_error" >&2
	exit 1
fi

for path in \
	"scripts/install-runner-host.sh" \
	"scripts/firecracker-release.sh" \
	"scripts/firecracker-ci-assets.sh" \
	"scripts/build-rootfs-template.sh" \
	"scripts/configure-host-nat.sh" \
	"scripts/create-golden-snapshot.sh" \
	"bin/sandbox-daemon" \
	"bin/code-daemon"; do
	if [[ ! -f "${bundle_dir}/${path}" || ! -x "${bundle_dir}/${path}" ]]; then
		echo "ERROR: bundle missing or non-executable: ${path}" >&2
		ls -l "${bundle_dir}/${path}" >&2 2>/dev/null || true
		exit 1
	fi
done

# The daemon is PID 1 of every guest. CI installs exactly the Go in go.mod, so
# require an exact match, not just the go line's minimum, and require the
# manifest to name the same Go.
go_pin="go$(awk '$1 == "go" { print $2; exit }' "${ROOT}/go.mod")"
daemon_go="$(go version "${bundle_dir}/bin/sandbox-daemon")"
if [[ "$daemon_go" != *": ${go_pin}" ]]; then
	echo "ERROR: bin/sandbox-daemon must be built with exactly ${go_pin} (go.mod); got ${daemon_go}" >&2
	exit 1
fi
if [[ "go$(jq -r .go_version "$manifest")" != "$go_pin" ]]; then
	echo "ERROR: MANIFEST.json go_version must be ${go_pin#go}, the Go that built bin/sandbox-daemon" >&2
	exit 1
fi

for daemon in sandbox-daemon code-daemon; do
	if [[ "$(jq -r ".binaries[\"${daemon}\"].sha256" "$manifest")" != "$(sha256sum "${bundle_dir}/bin/${daemon}" | awk '{print $1}')" ]]; then
		echo "ERROR: MANIFEST.json binaries.${daemon}.sha256 does not match bin/${daemon}" >&2
		exit 1
	fi
done

echo "OK    golden-build bundle v3 self-test passed"
