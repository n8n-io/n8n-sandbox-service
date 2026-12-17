# Quickstart: Firecracker runner (Linux)

Run the API from Docker Hub and a Firecracker runner on a Linux host with KVM.
One runner process per machine; scale by adding hosts.

Full tarball contract: [BUNDLE.md](../BUNDLE.md).

## Requirements

- Ubuntu 24.04 (or 22.04 with the HWE kernel), amd64, `/dev/kvm`, root for the runner. The host kernel must be 5.16 or later with a TSC-based clocksource (`tsc`, or `hyperv_clocksource_tsc_page` on Azure): restores advance the guest clock with `KVM_CLOCK_REALTIME` ([Guest clock](../internal/runner/runtime/firecracker.ee/README.md#guest-clock))
- 12 GiB of RAM or more for the `SANDBOX_RUNNER_CAPACITY_TOTAL=10` used below.
  The runner keeps 4 GiB for itself and needs 576 MiB per sandbox (512 MiB
  guest plus 64 MiB), and it stops at startup when the set capacity does not
  fit ([Firecracker slots](configuration.md#firecracker-slots)). On a smaller
  host, lower the capacity or leave it unset to derive it.
- `crane` or `docker` on PATH — section 1 unpacks the pinned sandbox OCI image
  with whichever is present. Later sections use Docker to run the API and runner.
  `install-runner-host.sh` does not install either.
- Nested KVM off on the host (`kvm_intel`/`kvm_amd` `nested` is `N`/`0`).
  `install-runner-host.sh` writes `/etc/modprobe.d/n8n-sandbox-kvm.conf` and
  exits with status 3 while the loaded module still reports `Y`/`1`; reboot and re-run. This
  includes re-running it on a host installed before this requirement.
- Outbound HTTPS (GitHub Releases, Docker Hub, Firecracker CI on S3)
- Go (the version in `go.mod`) only if building the runner from source instead of pulling the Docker image

## 1. Golden-build bundle

Pick a [service release](https://github.com/n8n-io/n8n-sandbox-service/releases) version.
Download its tarball and build the host-local snapshot:

```bash
VERSION=1.3.4
curl -fsSL -o firecracker-golden-build.tar.gz \
  "https://github.com/n8n-io/n8n-sandbox-service/releases/download/service/v${VERSION}/firecracker-golden-build-${VERSION}.tar.gz"
tar xzf firecracker-golden-build.tar.gz
cd firecracker-golden-build

sudo ./scripts/install-runner-host.sh --download-ci-assets

source /srv/firecracker/ci-assets/manifest.env
SANDBOX_IMAGE="$(jq -r .sandbox_image.ref MANIFEST.json)"
sudo env \
  FIRECRACKER_CI_VMLINUX="$FIRECRACKER_CI_VMLINUX" \
  SANDBOX_IMAGE="$SANDBOX_IMAGE" \
  FIRECRACKER_ROOTFS_SIZE_MB="$(jq -r .firecracker_rootfs_size_mb MANIFEST.json)" \
  TEMPLATE_DIR=/srv/firecracker/template \
  ./scripts/build-rootfs-template.sh

sudo ./scripts/create-golden-snapshot.sh \
  --kernel /srv/firecracker/template/vmlinux \
  --ext4 /srv/firecracker/template/rootfs.ext4 \
  --daemon-bin ./bin/sandbox-daemon \
  --out /srv/firecracker/snapshots

sudo ln -sf snapshot_mem /srv/firecracker/snapshots/mem
sudo ln -sf snapshot_state /srv/firecracker/snapshots/state

export GIT_SHA="$(jq -r .git_sha MANIFEST.json)"
```

The create script writes `snapshot_mem`, `snapshot_state` and `boot.json` as one set; keep them together (see [configuration.md](configuration.md#golden-snapshot-boot-parameters-bootjson)). Snapshots are not portable, so rebuild on every runner host.

Alternatively, set `SANDBOX_RUNNER_FIRECRACKER_CREATE_SNAPSHOT_SCRIPT` and
`SANDBOX_RUNNER_FIRECRACKER_DAEMON_BIN` and let the runner create the snapshot on
first start (this is what production VM images do).

The runner creates the snapshot only when it is missing, and Firecracker cannot
restore a snapshot taken by another release. When upgrading a host in place to a
bundle with a different `firecracker_version`, remove the old set from
`/srv/firecracker/snapshots` first.

The runner refuses a template whose `vmlinux` is not owned by root, is writable
by group or other, or is not readable by all. A template built by a bundle that
left it owned by uid 1000 has to be rebuilt, together with the snapshot set that
was booted from it. Changing the owner is not enough: the kernel may already
have been changed.

## 2. Runner

### Option A: Docker Hub image (recommended)

```bash
docker pull "n8nio/n8n-sandbox-service-runner-firecracker:${VERSION}"
```

The image is linux/amd64 only and ships `sandbox-runner` plus Firecracker/jailer
binaries. Run on the host with `/dev/kvm`, snapshot paths mounted, and the same env
vars as section 4 (use the image entrypoint instead of `/usr/local/bin/sandbox-runner`).

### Option B: Build from source

Build at the same commit as the bundle:

```bash
git clone https://github.com/n8n-io/n8n-sandbox-service.git
cd n8n-sandbox-service
git checkout "$GIT_SHA"
make runner-firecracker
sudo install -m 0755 bin/runner-firecracker /usr/local/bin/sandbox-runner
```

## 3. API + mTLS (same host)

From the extracted bundle directory:

```bash
export VERSION API_KEY=test SANDBOX_API_RUNNER_REGISTRATION_TOKEN=dev-reg-token
export SANDBOX_API_RUNNER_API_KEY=runner-test API_TLS_DNS=sandbox-api-local

curl -fsSL -o bootstrap-mtls.sh \
  https://raw.githubusercontent.com/n8n-io/n8n-sandbox-service/main/scripts/bootstrap-mtls.sh
chmod +x bootstrap-mtls.sh
./bootstrap-mtls.sh --out-dir .tls --api-san "$API_TLS_DNS" --control-sans localhost --force
# The API image runs as uid 100, gid 101 and the keys are mode 600.
sudo chown -R 100:101 .tls/api

docker run -d --name sandbox-api --network host \
  -v "$(pwd)/.tls/api:/tls:ro" \
  -e SANDBOX_API_LISTEN_ADDR=127.0.0.1:8080 \
  -e SANDBOX_API_GRPC_LISTEN_ADDR=127.0.0.1:9090 \
  -e SANDBOX_API_KEYS="$API_KEY" \
  -e SANDBOX_API_RUNNER_REGISTRATION_TOKEN="$SANDBOX_API_RUNNER_REGISTRATION_TOKEN" \
  -e SANDBOX_API_RUNNER_API_KEY="$SANDBOX_API_RUNNER_API_KEY" \
  -e SANDBOX_API_GRPC_TLS_CERT_FILE=/tls/grpc-server.crt \
  -e SANDBOX_API_GRPC_TLS_KEY_FILE=/tls/grpc-server.key \
  -e SANDBOX_API_GRPC_TLS_CLIENT_CA_FILE=/tls/ca.crt \
  -e SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_CA_FILE=/tls/ca.crt \
  -e SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_CERT_FILE=/tls/control-grpc-api-client.crt \
  -e SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_KEY_FILE=/tls/control-grpc-api-client.key \
  -e SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_SERVER_NAME=localhost \
  "n8nio/n8n-sandbox-service-api:${VERSION}"
```

## 4. Start the runner

`SANDBOX_RUNNER_HTTP_BASE_URL` uses `localhost` rather than `127.0.0.1` even
though the listener binds the loopback address. The API verifies each runner's
certificate against the host the runner advertises here, and `bootstrap-mtls.sh`
issues DNS SANs only, so an IP would fail verification.

```bash
TLS_DIR="$(pwd)/.tls"   # directory that contains api/ and runner/

sudo env \
  SANDBOX_RUNNER_ID="$(hostname)" \
  SANDBOX_RUNNER_LISTEN_ADDR=127.0.0.1:8081 \
  SANDBOX_RUNNER_HTTP_BASE_URL=https://localhost:8081 \
  SANDBOX_RUNNER_DATA_DIR=/var/sandboxes \
  SANDBOX_RUNNER_CAPACITY_TOTAL=10 \
  SANDBOX_RUNNER_API_KEYS="$SANDBOX_API_RUNNER_API_KEY" \
  SANDBOX_RUNNER_API_GRPC_ADDR=127.0.0.1:9090 \
  SANDBOX_RUNNER_REGISTRATION_TOKEN="$SANDBOX_API_RUNNER_REGISTRATION_TOKEN" \
  SANDBOX_RUNNER_REGISTRATION_GRPC_CA_FILE="$TLS_DIR/runner/ca.crt" \
  SANDBOX_RUNNER_REGISTRATION_GRPC_CERT_FILE="$TLS_DIR/runner/grpc-client.crt" \
  SANDBOX_RUNNER_REGISTRATION_GRPC_KEY_FILE="$TLS_DIR/runner/grpc-client.key" \
  SANDBOX_RUNNER_REGISTRATION_GRPC_SERVER_NAME="$API_TLS_DNS" \
  SANDBOX_RUNNER_CONTROL_GRPC_LISTEN_ADDR=127.0.0.1:9091 \
  SANDBOX_RUNNER_CONTROL_GRPC_ADVERTISE_ADDR=127.0.0.1:9091 \
  SANDBOX_RUNNER_CONTROL_GRPC_TLS_CERT_FILE="$TLS_DIR/runner/control-grpc-server.crt" \
  SANDBOX_RUNNER_CONTROL_GRPC_TLS_KEY_FILE="$TLS_DIR/runner/control-grpc-server.key" \
  SANDBOX_RUNNER_CONTROL_GRPC_TLS_CLIENT_CA_FILE="$TLS_DIR/runner/ca.crt" \
  /usr/local/bin/sandbox-runner
```

Defaults for Firecracker paths (`/opt/firecracker/bin`, `/srv/firecracker/...`) match
`install-runner-host.sh`. Override via [configuration.md](configuration.md).
Creates and volume builds leave the volume cache's unused budget (20 GiB less
what it holds) free on the data disk; on a smaller disk, lower `SANDBOX_RUNNER_VOLUME_CACHE_MAX_BYTES`.

## Code sandboxes (optional)

A runner serves [code sandboxes](API.md#code-sandboxes) from a second template and snapshot. Build them in the bundle directory, from the code base image, with the code daemon as init. The guest RAM is `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB` (default 1024) plus 256 MiB, and the runner refuses to start with a snapshot of another size:

```bash
sudo env \
  FIRECRACKER_CI_VMLINUX="$FIRECRACKER_CI_VMLINUX" \
  SANDBOX_IMAGE="$(jq -r .code_base_image.ref MANIFEST.json)" \
  FIRECRACKER_ROOTFS_SIZE_MB="$(jq -r .firecracker_rootfs_size_mb MANIFEST.json)" \
  TEMPLATE_DIR=/srv/firecracker/code/template \
  ./scripts/build-rootfs-template.sh

sudo env MEM_MIB=1280 VCPUS=1 VOLUME_DRIVES=1 ./scripts/create-golden-snapshot.sh \
  --kernel /srv/firecracker/code/template/vmlinux \
  --ext4 /srv/firecracker/code/template/rootfs.ext4 \
  --daemon-bin ./bin/code-daemon \
  --init-name code-daemon \
  --out /srv/firecracker/code/snapshots

sudo ln -sf snapshot_mem /srv/firecracker/code/snapshots/mem
sudo ln -sf snapshot_state /srv/firecracker/code/snapshots/state
```

Then add `SANDBOX_RUNNER_SANDBOX_KINDS=general,code` to the runner in step 4 and `SANDBOX_API_SANDBOX_KINDS=general,code` to the API in step 3. Keep `general`: volume builds run on it. Publish a [runtime volume](code-runtime-volume.md) before creating a code sandbox. Another `SANDBOX_RUNNER_FIRECRACKER_CODE_DIR` or `SANDBOX_RUNNER_FIRECRACKER_CODE_DAEMON_BIN` is in [configuration.md](configuration.md).

## 5. Verify

```bash
curl -fsS http://127.0.0.1:8080/healthz
# -k because the runner serves TLS with the private CA generated above.
curl -fsSk https://127.0.0.1:8081/readyz

export SANDBOX_API_BASE=http://127.0.0.1:8080 SANDBOX_API_KEY="$API_KEY"
curl -fsS -H "X-Api-Key: $SANDBOX_API_KEY" -X POST "$SANDBOX_API_BASE/sandboxes" -d '{}'
```

Or run the full smoke script (from a checkout of the repository; the bundle does not contain it):

```bash
SANDBOX_API_BASE=http://127.0.0.1:8080 SANDBOX_API_KEY=test ./scripts/smoke-sandbox.sh
```

## Next steps

- [Configuration](configuration.md) — all runner and API env vars
- [REST API](API.md) — sandbox exec, files, lifecycle
- [Firecracker runtime notes](../internal/runner/runtime/firecracker.ee/README.md) — networking and limits
