# Release Process

Three release pipelines: the service release, which publishes every deployable image under one version, the SDK, and the Task API v1 contract suite.

One version — `VERSION`, mirrored into the chart's `appVersion` — covers the API, the three runners, the sandbox image and the code base image. The six images are built from the same commit and only supported together: the sandbox image embeds `cmd/daemon` and the code base image embeds `cmd/code-daemon`, the runners speak an internal contract to those daemons, and the Firecracker guest rootfs is packed from the sandbox image pinned in the golden-build bundle. The SDK is versioned independently in `sdk/package.json` because its consumers do not deploy this service.

```mermaid
flowchart TD
    subgraph alpha ["Alpha (every push to main)"]
        A[Push to main] --> B[release-alpha]
        B --> C[Build images]
        C --> D[Push to GHCR -dev packages\napi / runner-dind / runner-firecracker / sandbox / code-base\n:alpha + :sha]
    end

    subgraph versioned ["Versioned Release (all deployable images)"]
        E[Manual: Run Release Prep] --> F[Bump VERSION + chart appVersion\nCreate release branch + PR]
        F --> G[Release Validate CI\n+ Sysbox and Firecracker e2e on Azure]
        G --> H{Merge PR}
        H --> I[Run tests]
        I --> J[Build + push multi-arch\nimages to Docker Hub]
        J --> K[Create git tag +\nGitHub Release +\ngolden-build tarball]
        K --> L[Open post-release\nversion-bump PR to main]
    end

    subgraph sdk ["SDK Release"]
        M[Manual: Run SDK Release Prep] --> N[Bump sdk/package.json\nCreate release branch + PR]
        N --> O{Merge PR}
        O --> P[Build + publish\nto npm]
        P --> Q[Create git tag +\nGitHub Release]
        Q --> R[Open post-release\nversion-bump PR to main]
    end
```

## Alpha releases

Every push to `main` runs `release-alpha`, which pushes `ghcr.io/n8n-io/n8n-sandbox-service-{api,runner-dind,runner-firecracker,sandbox,code-base}-dev` tagged `:alpha` and `:<full_sha>`. The Firecracker runner image is `linux/amd64` only.

### Dev image retention

Alpha and staging candidates share the `-dev` packages. They are separate packages rather than extra tags on the GHCR release packages, so the prune, which only lists the `-dev` packages, can never delete a release, and no dev tag can overwrite one. `prune-dev-images` runs daily and deletes versions older than 30 days, except the newest 50 tagged ones, anything tagged `:alpha`, and the platform images and attestations a kept image lists. Run it by hand with `dry_run` to see what it would delete.

## Service release (Docker Hub)

Publishes to Docker Hub under the version in `VERSION`, tagged `{version}`, `latest` and `stable`:

- `n8nio/n8n-sandbox-service-api`
- `n8nio/n8n-sandbox-service-runner-dind`
- `n8nio/n8n-sandbox-service-runner-firecracker` (`linux/amd64` only; needs KVM on the host)
- `n8nio/n8n-sandbox-service-runner-remote`
- `n8nio/n8n-sandbox-service-sandbox`
- `n8nio/n8n-sandbox-service-code-base`

Every tag is also pushed to `ghcr.io/n8n-io/` under the same image name, without the `n8nio/` prefix.

Deploy the same `{version}` for all six. There is no compatibility matrix; the runner/daemon contract can change on any commit.

### Steps

1. Actions → **Service Release Prep**, choosing `patch`, `minor` or `major`. The optional `version` input releases an exact `x.y.z` instead (use it to skip a number a past release burned).
2. The workflow bumps `VERSION` and the chart `appVersion` (`scripts/set-release-version.sh`), then rejects the version unless it is unused (no `service/v{version}` tag, no `service/release/{version}` branch) and strictly newer than every version already released or in flight — the highest of all `service/v*` tags and `service/release/*` branches. Releases build from the tip of `main`, so a lower number would ship newer code while moving `latest`/`stable` backwards. Staging candidates carry a suffix and do not raise the floor. It then creates `service/release/{version}` and opens a PR.

   This orders the *starts* of releases, not their merges. If two release PRs are open, merge them in ascending version order.
3. **Service Release Validate** fails if `VERSION` and `appVersion` disagree, runs the Go and SDK checks and tests, builds the six amd64 images, runs the code base image contract test, and runs the Sysbox and Firecracker e2e suites on Azure VMs (the same workflows the `e2e-sysbox` / `e2e-firecracker` PR labels trigger). The main `CI` workflow does not run on release PRs. CI on `main` only exercises the privileged-Docker lane, so this is where the Docker (Sysbox) and Firecracker runners get e2e. The remote runner is only built. Allow about an hour; re-run a flaky lane from the validate run rather than re-prepping.
4. Merge the PR. **Service Publish** runs tests, then builds and pushes the multi-arch images to Docker Hub.

   Jobs build from the PR's merge commit and take the version from the branch name (`service/release/{version}`), cross-checked against `VERSION`, so a PR that bumps to a different number fails before anything is pushed. Publishing also aborts up front if `service/v{version}` already exists.

   `release-metadata` then packages `firecracker-golden-build-{version}.tar.gz` and attaches it to the GitHub Release, creates the `service/v{version}` tag, and opens a post-release PR syncing `VERSION` and `appVersion` back to `main`.
5. Merge the post-release PR. The chart publish workflow then ships a chart whose default image tags already exist.
6. Pin the tarball digest before baking a runner image from this version (see [Verifying the tarball](../BUNDLE.md#verifying-the-tarball)).

### Retagging a published image

Actions → **Retag Service Image** points existing tags (for example `1.1.1 latest stable`) of one image at a manifest digest that is already in the registries, to recover from a release that tagged the wrong images. It cannot build or delete anything.

### Firecracker golden-build asset

Each service release and staging prerelease attaches `firecracker-golden-build-{version}.tar.gz`. Contents, `MANIFEST.json` fields, packaging and the rollout order for Firecracker hosts are in [BUNDLE.md](../BUNDLE.md). The rule that matters for releases: rebuild the golden snapshot on every runner VM from the bundle for the exact version you ship, roll `runner-firecracker` to that version only afterwards, then roll API, dind and sandbox to the same version, and gate on `scripts/smoke-sandbox.sh`.

## Staging candidates (pre-merge)

Actions → **Publish Service Staging** on a feature branch:

1. Optionally runs unit tests.
2. Builds and pushes all five images to the GHCR `-dev` packages tagged `{VERSION}-staging.{short_sha}` (override with the `version` input) and the full commit SHA.
3. Creates a GitHub prerelease `service/v{version}` at the built commit with the golden-build tarball, which pins the `-dev` sandbox candidate by digest.

A bare `x.y.z` `version` input is rejected: candidates and releases share the `service/v*` namespace, which release prep reads to order releases, so a candidate tagged `service/v1.3.0` would block the real 1.3.0. Keep a suffix. `latest`, `stable`, `alpha` and full commit SHAs are rejected too, because those tags already mean something else.

A label is also single-use: prereleases are immutable, so the workflow reserves the `service/v{version}` tag before pushing any image and fails if it already exists — a run that fails later has still spent its label. Publish the same commit again under a new label, for example `1.3.5-staging.abc1234.2`.

Candidates fall under [dev image retention](#dev-image-retention), so the images of an old candidate, and the sandbox image its bundle pins, may be gone.

After deploying a candidate, run `SMOKE_ENV=<env> scripts/smoke-sandbox.sh` against it (the preset file is described in [development.md](development.md#tests)). Firecracker hosts need the prerelease tarball and a snapshot rebuild before the new `runner-firecracker` image rolls out.

## Sandbox image

Ships with the service release; no separate version or workflow. Firecracker runners consume it at build time, not run time: the guest rootfs is packed from the image pinned as `sandbox_image.ref` in the bundle `MANIFEST.json`, so shipping a new sandbox image to Firecracker hosts needs a rootfs rebake and snapshot rebuild. Rolling the sandbox image tag alone only affects the Docker/sysbox runner.

## Code base image

Ships with the service release; no separate version or workflow. Built from `Dockerfile.code-base` for `SANDBOX_RUNNER_DOCKER_CODE_IMAGE`. It holds the code daemon only: no Node.js and no runtime. The daemon reads the runtime registry from `/mnt/code-runtime/runtimes.json` and does not start without it. The service mounts the [runtime volume](code-runtime-volume.md) there. The golden-build bundle pins it as `code_base_image.ref`, to build the Firecracker code base rootfs ([BUNDLE.md](../BUNDLE.md#build-rootfs-templatesh)).

## SDK release (npm)

Publishes `@n8n/sandbox-client`. Version in `sdk/package.json`, independent of `VERSION`.

1. Actions → **SDK Release Prep**, choosing `patch`, `minor` or `major`.
2. Merge the release PR. **SDK Publish** publishes to npm, creates the `sdk/v{version}` tag and GitHub Release, and opens a post-release PR.
3. Merge the post-release PR.

## Contract suite release (GitHub Release)

Attaches `n8n-sandbox-contract-tests-{version}.tgz` to the `contract-tests/v{version}` GitHub Release. It is not published to npm. Version in `contract-tests/package.json`, independent of `VERSION`. The publish workflow releases only after the suite passes against the service built from the merge commit. Steps are in [contract-tests/README.md](../contract-tests/README.md#release).

## Git tag namespaces

- Service: `service/v{version}` — covers all six images
- SDK: `sdk/v{version}`
- Contract suite: `contract-tests/v{version}`

Release tags are immutable. All three are created without force with the release GitHub App's token, so a tag always points at the commit its images and assets were built from, which is what makes the `git_sha` check in [BUNDLE.md](../BUNDLE.md) meaningful. A tag ruleset on `service/v*` and `sdk/v*` blocks moving and deleting them and only lets the app create them, and release immutability is enabled on the repository: a published release or prerelease keeps its assets and tag for good, and its tag name can never be reused, so the tarball is attached in the `gh release create` call itself. Releases made before the setting was enabled stay mutable. `sandbox/v{version}` tags predate version unification and are no longer created.
