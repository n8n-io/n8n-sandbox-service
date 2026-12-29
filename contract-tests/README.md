# Task API v1 contracts

Run against a disposable test stack with room for two 384 MiB code sandboxes. The [local stack](../docs/development.md#running-locally) publishes the `n8n-js` test runtime. It reads `code` from `task.json` and returns `{ result, console }`. These tests run JavaScript, including tasks that wait for cancellation or timeout.

```sh
# From the repository root, with the local stack running
cd contract-tests
pnpm install --frozen-lockfile
SANDBOX_API_KEY=test pnpm test
```

`SANDBOX_URL` defaults to `http://localhost:8080`. `SANDBOX_RUNTIME_VERSION` defaults to `0.0.0-e2e`. The HTTP adapter checks status codes and NDJSON framing without the SDK. Each test uses a unique name and deletes its sandboxes by name.

## CI

CI builds the service from each PR to `main` and runs two suites against it: the suite from the PR, and the suite and HTTP adapter from the latest `contract-tests/v*` tag. The released suite stops a PR from changing the service and its assertions together.

To correct a wrong assertion, first release a suite that accepts both the old and the new behavior. Then change the service.

## Use the suite in another repository

`pnpm pack` builds an ESM package with the shared scenarios and types, not the HTTP adapter. It is not on npm. Each release attaches the tarball to the `contract-tests/vX.Y.Z` [GitHub Release](https://github.com/n8n-io/n8n-sandbox-service/releases). Install it from the release URL as a dev dependency alongside Vitest 4.1.1 or later in the 4.x line:

```sh
pnpm add -D https://github.com/n8n-io/n8n-sandbox-service/releases/download/contract-tests/v1.0.0/n8n-sandbox-contract-tests-1.0.0.tgz
```

In a Vitest test file:

```ts
import { taskApiV1Contract } from "@n8n/sandbox-contract-tests/v1";
import { createClient } from "./adapter.js";

taskApiV1Contract(createClient, "0.0.0-e2e");
```

Return a `TaskApiClient` from `createClient`. Delegate to the client under test. Translate `TaskRequest.code` to the runtime input, keep the task ID and timeout, and return events as they arrive. Reject requests refused before streaming with `status` and the original `code` or `reason`. Do not retry refusals. Treat a missing name as success during cleanup.

## Versions

The suite follows semver. A major version means a breaking change to the Task API v1 guarantees: a previously conforming client may need to change. Use minor versions for compatible additions and patches for fixes.

`version` in `package.json` is the last released version. `0.0.0` means no release yet.

## Release

Before the first release, add `refs/tags/contract-tests/v*` to the repository’s `release-tags` ruleset. Keep immutable releases enabled. Finish each release before starting the next.

1. Actions → **Contract Tests Release Prep**, choosing **`major` for the first release (`1.0.0`)**. For later releases choose `patch`, `minor` or `major`. The optional `version` input releases an exact `x.y.z` instead. The workflow rejects a version that is not newer than every `contract-tests/v*` tag and `contract-tests/release/*` branch. It creates `contract-tests/release/{version}` from `main` and opens a PR that bumps `package.json`.
2. **Contract Tests Release Validate** checks that the version matches the branch and runs the suite against the service built from the PR.
3. Merge the PR. **Contract Tests Publish** runs the suite again against the service built from the merge commit, with `make up`. Only if it passes, it packs `n8n-sandbox-contract-tests-{version}.tgz`, creates the `contract-tests/v{version}` tag and the GitHub Release with the tarball, installs the tarball from its release URL with pnpm, and opens a post-release PR that syncs the version to `main`.
4. Merge the post-release PR.

Never move or reuse a published tag. If upload fails after tagging, check the tag against the tested merge SHA and inspect any draft before completing it with the tarball from that commit. If the install check fails after publication, retry the install above with the released version and sync `package.json` to `main` by PR. Fix a broken tarball in a new version.
