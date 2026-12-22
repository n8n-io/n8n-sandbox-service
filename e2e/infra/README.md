# E2E VM (Azure)

Terraform config that provisions an ephemeral Ubuntu 24.04 VM in Azure for running e2e tests with sysbox. Creates: VNet, subnet, NSG, public IP, NIC, and VM.

The NSG admits SSH only from `ssh_source_address_prefix`. The provision scripts
set it to the public IPv4 of the machine running them, as a `/32`; set
`E2E_SSH_SOURCE_CIDR` to an IPv4 CIDR from `/24` to `/32` to override it, for
example when a VPN routes Azure traffic out through a different address.

In CI, the Sysbox workflow uses `e2e/infra/scripts/provision-e2e-vm.sh` and
`e2e/infra/scripts/cleanup-e2e-vm.sh` to manage the Azure VM. That workflow runs
on manual dispatch, on PRs labeled `e2e-sysbox`, and as a job of `Service
Release Validate` on every service release PR.

The same Terraform VM shape is also reused by the Firecracker e2e lane via
`e2e/infra/scripts/provision-firecracker-e2e-vm.sh`. That path runs
`scripts/firecracker.ee/setup-firecracker-e2e-vm.sh` on the VM (nested KVM
preflight, Firecracker/jailer, rootfs from `Dockerfile.sandbox` + CI `vmlinux`,
golden snapshot). The Firecracker workflow runs on manual dispatch, on PRs
labeled `e2e-firecracker`, as a job of `Service Release Validate` on every
service release PR, and as a job of `CI` on every push to a PR into `main` that
changes Firecracker code. `.github/ci-filters/ci.yml` (plus the
`FIRECRACKER_ONLY` check on changed `e2e/tests/` files in
`.github/workflows/ci.yml`) holds that rule. Each run boots two VMs for about 20 minutes. A PR from a fork gets a
warning instead, because a fork has no secrets; a maintainer has to run the
lane. For other changes, such as the daemon or `Dockerfile.sandbox`, add the
label. The wrapper destroys the VMs on exit, and a separate step runs
`e2e/infra/scripts/cleanup-e2e-vm.sh` again, even when the run is cancelled.
Neither fails the job when cleanup fails; the sweep below catches
what they leave behind.

Every 6 hours, the `Sweep stale E2E VMs` workflow runs
`e2e/infra/scripts/sweep-e2e-vms.sh`. It deletes the VMs, NICs, public IPs,
NSGs, disks and VNets tagged `purpose=sandbox-service-e2e` that are more than
1 hour old, plus the OS disks of the VMs it deletes, and fails if a deletion
fails.

## Prerequisites

- [Terraform](https://developer.hashicorp.com/terraform/install) >= 1.0
- Azure CLI authenticated (`az login`)
- An existing Azure resource group

## Usage

For the Firecracker lane, run the full provision/test/cleanup flow from the
repository root:

```bash
RESOURCE_GROUP=my-resource-group bash e2e/run-firecracker-azure.sh
```

Any extra arguments are passed to `e2e/run-firecracker.sh` on the VM:

```bash
RESOURCE_GROUP=my-resource-group \
  bash e2e/run-firecracker-azure.sh e2e/tests/sandbox-api.spec.ts
```

The wrapper collects logs on failure and destroys the Azure VM resources on
exit.

## Firecracker assets

Firecracker e2e provisioning allows overriding:

- `FIRECRACKER_E2E_LOCATION`: optional Azure region override.
- `FIRECRACKER_E2E_VM_SIZE`: optional VM size override; Firecracker runs default
  to `Standard_E4ds_v6`, the stage runners' size. Keep it in the runners' VM
  family, because the guest sees that family's CPU features. v6 sizes need a
  Gen2 image with NVMe support (the Ubuntu 24.04 image has both).
- `FIRECRACKER_VERSION`: optional Firecracker release override; defaults to
  the pin in `scripts/firecracker.ee/firecracker-release.sh`.
- `FIRECRACKER_TARBALL_SHA256`: required when overriding to a Firecracker
  release other than the pinned one.
- `FIRECRACKER_E2E_ROOTFS_SIZE_MB`: optional ext4 rootfs size; defaults to
  `2048`.
- `FIRECRACKER_E2E_SNAPSHOT_MEM_MIB`: optional guest memory for local snapshot
  generation; defaults to `512`.
- `FIRECRACKER_E2E_SNAPSHOT_VCPUS`: optional vCPU count for local snapshot
  generation; defaults to `1`.
- `SANDBOX_IMAGE`: optional local tag for the sandbox image built from
  `Dockerfile.sandbox` during setup; defaults to `n8n-sandbox:e2e-firecracker`.
- `SANDBOX_ROOTFS_TAR`: optional pre-exported rootfs tar (skips docker build).
- `E2E_PEER_VM_ENABLED`: when `true`, provisions a second VM on the same subnet
  for Firecracker two-runner e2e. Both hosts are set up in parallel via
  `e2e_setup_firecracker_host` (repo transfer + `setup-firecracker-e2e-vm.sh`).

Every Firecracker host, the peer included, first installs the latest
`linux-azure` and reboots into it, so a kernel update can fail the lane without a
code change.

The Firecracker e2e setup builds the bootable template locally on the VM:

1. Install the configured Firecracker release and jailer.
2. Download the Firecracker CI `vmlinux` pinned in
   `scripts/firecracker.ee/firecracker-ci-assets.sh`.
3. Build `Dockerfile.sandbox` (or use `SANDBOX_ROOTFS_TAR`) and pack
   `/srv/firecracker/template/rootfs.ext4`.
4. Build the n8n sandbox daemon locally and inject it into the rootfs.
5. Boot the VM locally and write `snapshots/mem` and `snapshots/state`.

The e2e asset contract is the configured Firecracker release, the pinned
Firecracker CI kernel, the sandbox image userspace, and the locally built
sandbox daemon. The e2e VM generates the bootable template and snapshot from
those pinned inputs locally.

The setup writes `/srv/firecracker/manifest.json` for diagnostics:

```json
{
  "firecracker_version": "<configured release without the v>",
  "kernel_version": "<guest kernel version from the vmlinux banner, e.g. 6.1.188>",
  "azure_vm_size": "Standard_E4ds_v6",
  "cpu_model": "Intel(R) Xeon(R) Platinum ...",
  "cpu_flags": "...",
  "kvm_tsc_scaling": "1",
  "kernel_file_type": "ELF 64-bit LSB executable, x86-64, ...",
  "rootfs_file_type": "Linux rev 1.0 ext4 filesystem data, ..."
}
```
