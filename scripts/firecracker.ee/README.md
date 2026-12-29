# Firecracker golden-build scripts (enterprise)

Canonical source for scripts packaged into
`firecracker-golden-build-<version>.tar.gz` and run on runner hosts. The `.ee` directory name marks them as Firecracker enterprise-licensed
code (see `AGENTS.md`).

| Script | Role |
|--------|------|
| `install-runner-host.sh` | Host packages, Firecracker/jailer, dirs, NAT |
| `firecracker-release.sh` | The Firecracker release pin (version + tarball SHA-256) and installer; also used by `Dockerfile.ee.runner-firecracker` |
| `bump-firecracker.sh` | Move that pin to the newest patch of the same line (weekly workflow, not in the bundle) |
| `check-firecracker-advisories.sh` | Report published advisories unfixed at the pin and a pinned line outside upstream's patch window (weekly workflow, not in the bundle) |
| `firecracker-ci-assets.sh` | Download the pinned `vmlinux` from Firecracker's weekly CI builds, verify its SHA-256 |
| `bump-firecracker-kernel.sh` | Move that pin to the newest same-line kernel in those builds (weekly workflow, not in the bundle) |
| `build-rootfs-template.sh` | `rootfs.ext4` from the sandbox or code base OCI image + `vmlinux` |
| `configure-host-nat.sh` | Host MASQUERADE / FORWARD for `fc-veth+` |
| `create-golden-snapshot.sh` | Host-local golden snapshot (injects the daemon, started by tini) |
| `setup-firecracker-e2e-vm.sh` | Full e2e VM bootstrap (uses the scripts above) |

Packaging: `package-golden-build.sh` copies these into the
release tarball under `scripts/`, and `golden-build-README.md` into it as its
`README.md`. Contract: [BUNDLE.md](../../BUNDLE.md).

Azure VM provision/cleanup for e2e stays under `e2e/infra/scripts/`.
