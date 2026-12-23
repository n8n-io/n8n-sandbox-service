# Firecracker golden-build bundle contract

The sandbox service publishes `firecracker-golden-build-<version>.tar.gz` on each
`service/v*` GitHub Release (and staging prereleases). This document is the
source of truth for what the tarball contains and how consumers should use it.

## Container images vs tarball

| Artifact | Registry | When | Images |
| --- | --- | --- | --- |
| Versioned release | [Docker Hub](https://hub.docker.com/u/n8nio) | Merge `service/release/*` PR | `n8nio/n8n-sandbox-service-api`, `n8nio/n8n-sandbox-service-runner-dind`, `n8nio/n8n-sandbox-service-runner-firecracker` (amd64), `n8nio/n8n-sandbox-service-runner-remote`, `n8nio/n8n-sandbox-service-sandbox`, `n8nio/n8n-sandbox-service-code-base` — all at the same version |
| Alpha (every push to `main`) | GHCR `-dev` packages | `release-alpha` workflow | `ghcr.io/n8n-io/n8n-sandbox-service-{api,runner-dind,runner-firecracker,sandbox,code-base}-dev` (`:alpha`, `:<full_sha>`) |
| Staging candidates | GHCR `-dev` packages | Publish Service Staging workflow | Same five images (`:<version>-staging.<sha>`, `:<full_sha>`) |
| Golden build scripts | GitHub Release asset | Service release / staging | `firecracker-golden-build-{version}.tar.gz` (`bin/sandbox-daemon`, `bin/code-daemon` + host/snapshot scripts) |

Public adopters pull API, runner-dind, runner-firecracker, runner-remote, sandbox, and code base from Docker Hub on
versioned releases. Alpha and staging images only go to the `-dev` packages, which are
pruned after 30 days (see [docs/RELEASE.md](docs/RELEASE.md#dev-image-retention)); pin the
golden-build tarball `git_sha` to the image tag SHA.

Pin everything to the same commit: compare `MANIFEST.json` `git_sha` with the
commit the images were built from — the `service/v{version}` tag for a release,
the image's full-SHA tag for alpha and staging.

## Scope

The bundle ships (sources under `scripts/firecracker.ee/`):

- Generic runner host install (`install-runner-host.sh`)
- Firecracker release pin and install (`firecracker-release.sh`, sourced by the
  installer; the runner image installs from the same file)
- Firecracker CI kernel download (`firecracker-ci-assets.sh`)
- Rootfs template build from the sandbox or the code base OCI image (`build-rootfs-template.sh`)
- Golden snapshot creation (`create-golden-snapshot.sh`)
- Host NAT / forwarding (`configure-host-nat.sh`)
- Pre-built `bin/sandbox-daemon` and `bin/code-daemon` at package time
- `MANIFEST.json` with entrypoints, sandbox image pin, versions, and checksums
- E2e full bootstrap (`setup-firecracker-e2e-vm.sh`, shipped for reference)

Not in the bundle: VM image builds, secret and TLS material, systemd units, and
cloud network setup. Those are the operator's.

## Bundle layout (schema v3)

```text
firecracker-golden-build/
  MANIFEST.json
  README.md
  scripts/
    install-runner-host.sh
    firecracker-release.sh
    firecracker-ci-assets.sh
    build-rootfs-template.sh
    configure-host-nat.sh
    create-golden-snapshot.sh
    setup-firecracker-e2e-vm.sh
  bin/
    sandbox-daemon
    code-daemon
```

### Versions (`MANIFEST.json`)

| Key | Meaning |
| --- | --- |
| `version` | Release version of the tree the bundle was built from (the `VERSION` file). On a service release this is the tag all six images carry. |
| `bundle_version` | Label of this tarball. Equals `version` on a service release; on a staging prerelease it is the staging label (`{version}-staging.{sha}`). |
| `git_sha` | Commit the bundle was built from. This, not `version`, is the pin to correlate with the commit the container images were built from. |
| `sandbox_image.ref` | Authoritative pin for the guest rootfs: a digest ref (`repository@sha256:…`) of the image the publishing run pushed, so `tag` is empty. Release bundles pin the Docker Hub repository, staging bundles the GHCR `-dev` one. |
| `code_base_image.ref` | Pin for the code base rootfs, set as `sandbox_image.ref` is. |
| `firecracker_version` | Firecracker release the bundle pins (`firecracker-release.sh`). A snapshot only restores under the release that took it. |
| `firecracker_rootfs_size_mb` | Size of the guest rootfs in MiB, passed to `build-rootfs-template.sh` as `FIRECRACKER_ROOTFS_SIZE_MB`. |
| `go_version` | Go release that built `bin/sandbox-daemon` and `bin/code-daemon`, read back from the binary (e.g. `1.27.1`). |

Staging bundles are the case to be careful with: nothing is published at `version`
during a staging run, so use `bundle_version`, `git_sha`, and `sandbox_image.ref`
to identify what that candidate actually contains.

### Entrypoints (`MANIFEST.json`)

| Key | Script | Purpose |
| --- | --- | --- |
| `install_runner_host` | `scripts/install-runner-host.sh` | apt packages, Firecracker/jailer, dirs, sysctl, nested KVM off, NAT |
| `firecracker_ci_assets` | `scripts/firecracker-ci-assets.sh` | Download the pinned CI `vmlinux` and verify its SHA-256 |
| `build_rootfs_template` | `scripts/build-rootfs-template.sh` | Build `rootfs.ext4` from the sandbox or the code base image + install `vmlinux` |
| `create_snapshot` | `scripts/create-golden-snapshot.sh` | Host-local golden snapshot |
| `configure_host_nat` | `scripts/configure-host-nat.sh` | iptables MASQUERADE + FORWARD for `fc-veth+` |

All scripts in the tarball are packaged with mode `0755`.

### `install-runner-host.sh`

Runs as root. Installs host packages, Firecracker/jailer (version and checksum
from `firecracker-release.sh`), runtime directories, persistent
`net.ipv4.ip_forward`, nested KVM off (`/etc/modprobe.d/n8n-sandbox-kvm.conf`,
`update-initramfs -u`), and delegates to `configure-host-nat.sh`. It exits 3,
before NAT setup, while the loaded `kvm_intel`/`kvm_amd` still reports
`nested` on: reboot, then re-run.

Options: `--skip-packages`, `--skip-firecracker`, `--download-ci-assets`,
`--persist-nested-kvm-conf` (write the conf and update the initramfs only).

Out of scope: registry pulls, systemd units, secrets, installing the bundle
itself, the `runner-firecracker` binary.

### `build-rootfs-template.sh`

Inputs (flags or env):

- `FIRECRACKER_CI_VMLINUX` (or download via `firecracker-ci-assets.sh`)
- Exactly one of `SANDBOX_IMAGE` (OCI ref; needs crane or docker) or `SANDBOX_ROOTFS_TAR`
- `TEMPLATE_DIR` (writes `rootfs.ext4`, installs `vmlinux`)
- `FIRECRACKER_ROOTFS_SIZE_MB` (default `2048`; must leave ≥128MiB free after ext4 metadata for guest writes)

Must seed `/etc/resolv.conf` (remove image symlink first; write `8.8.8.8` / `1.1.1.1`).

Guest userspace comes from the sandbox image pinned in `MANIFEST.json`
(`sandbox_image.ref`, from `VERSION`). Snapshot create still injects the
service bundle's `bin/sandbox-daemon` as `/sandbox-daemon` (PID 1). After the
staged tree is normalized to `root:root`, `/home/user` is restored to `1000:1000`
so the daemon (which drops privileges) can write the workspace.

The same script builds the code base rootfs from the code base image pinned in
`MANIFEST.json` (`code_base_image.ref`). It is one rootfs for all n8n versions:
the runtime comes from the [runtime volume](docs/code-runtime-volume.md). Give it
its own `TEMPLATE_DIR`. `/work` is restored to `1000:1000` with mode `0700`, so
the code daemon can write the task files. The rootfs holds the files of the image
only, not its config. The code daemon is the init of the guest (`init=/code-daemon`):
it needs no environment and reads the runtime registry from the mounted runtime
volume. No runner starts this rootfs yet.

`vmlinux` is installed `root:root` with mode `0444` and must stay that way: the
runner binds it read-only into every jail and fails admission unless it is owned
by root, readable by all and not writable by group or other. `rootfs.ext4` is
owned by `1000:1000`, the jailer uid.

### `configure-host-nat.sh`

Idempotent shell equivalent of `EnsureHostNAT` in
`internal/runner/runtime/firecracker.ee/network/network.go`:

- `net.ipv4.ip_forward=1`
- `MASQUERADE` on the default-route interface
- `FORWARD` accept for `fc-veth+` and `ESTABLISHED,RELATED`

On cloud VMs the NIC may also need IP forwarding enabled at the cloud level;
without it host-originated traffic works while guest egress fails.

### `create-golden-snapshot.sh`

Needs `--kernel`, `--ext4`, `--daemon-bin` and `--out`. It installs the daemon
into the rootfs as `/NAME` and boots with `init=/NAME`. `--init-name NAME` sets
`NAME` (default `sandbox-daemon`); the code snapshot uses `--init-name code-daemon`.

### `bin/sandbox-daemon` and `bin/code-daemon`

linux/amd64 binaries built at package time. `MANIFEST.json` includes `sha256`
of each under `binaries` for verification.

## Verifying the tarball

The bundle runs as root on every runner host and its daemon is PID 1 of every
guest, and `MANIFEST.json` travels inside the tarball, so its checksums only
catch corruption, not a swap. Before extracting, check the download against the
two records kept outside it:

- the SHA-256 pinned in
  [n8n-cloud-infrastructure-next](https://github.com/n8n-io/n8n-cloud-infrastructure-next)
  (`vm-images/firecracker-sandbox-runner/golden-build-bundle.sha256`), one line
  per adopted version, taken from GitHub's asset digest — the file header has
  the command;
- `gh release verify-asset service/v{version} <file> --repo n8n-io/n8n-sandbox-service`,
  GitHub's signed release attestation. Releases published before immutability
  was enabled have none and rely on the pin alone.

That repo's `bake-golden-build-bundle.sh` checks the pin for every version and
the attestation for immutable releases, and refuses a missing pin or a mismatch.

## Consumer workflow

Step-by-step host setup: [docs/quickstart-firecracker-linux.md](docs/quickstart-firecracker-linux.md). The tarball's `README.md` ([source](scripts/firecracker.ee/golden-build-README.md)) carries the same commands for operators without a checkout.

## Packaging and CI

Package locally:

```sh
./scripts/firecracker.ee/package-golden-build.sh --version "$(tr -d '[:space:]' < VERSION)"
```

`sandbox_image.ref` defaults to `n8nio/n8n-sandbox-service-sandbox:{VERSION}` for local packaging. The release and staging workflows set `SANDBOX_IMAGE_REF` to the digest ref of the sandbox image they just pushed; `repository` and `tag` in the manifest derive from it, with `tag` empty for a digest ref, and anything after `@` that is not a full `sha256:` digest is rejected. `code_base_image` works the same way with `CODE_BASE_IMAGE_REF`, default `n8nio/n8n-sandbox-service-code-base:{VERSION}`.

CI runs `scripts/test-firecracker-golden-build-bundle.sh` (sandbox and code base
rootfs builds, resolv.conf check, image pins, tarball layout, executable entrypoints, daemon built with the Go in
`go.mod`). Release workflows attach the tarball to `service/v*` GitHub Releases.

## Copy-on-release rule

Deploy golden-build scripts only from the tarball for the exact service version
you ship. Do not fork rootfs/NAT/snapshot logic in consumer repos — call bundle
entrypoints or fail loudly when they are missing.

Rollout order per environment:

1. Verify the tarball (above), then install/replace the bundle on each runner
   host. Assert `git_sha` in `MANIFEST.json` matches the commit the runner image
   was built from (see above).
2. Ensure the rootfs template exists (`build_rootfs_template`; rebuild it when
   `sandbox_image.ref` or the kernel pinned in `firecracker-ci-assets.sh`
   changed).
3. Set `SANDBOX_RUNNER_FIRECRACKER_CREATE_SNAPSHOT_SCRIPT` (and
   `SANDBOX_RUNNER_FIRECRACKER_DAEMON_BIN`) so the runner creates the host-local
   golden snapshot on first `Prepare`, or run `create-golden-snapshot.sh` by hand.
   The runner creates it only when it is missing, and Firecracker cannot restore
   a snapshot taken by another release: when `firecracker_version` changes on a
   host that keeps its disk, remove the old snapshot first. Remove it after a
   template rebuild as well: it was booted from the old kernel and rootfs. A
   snapshot from before volume drives works without them; an older runner refuses
   one with them, so remove it before rolling back.
4. Roll `runner-firecracker` to the matching version — after step 3, never before.
   The runner stays unhealthy (`/readyz`, registration `Healthy=false`) until pin,
   snapshot and canary pass.
5. Roll API, dind and sandbox images to the same version.
6. Gate on `scripts/smoke-sandbox.sh` against the deployed API.
