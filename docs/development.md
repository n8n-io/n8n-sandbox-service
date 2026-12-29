# Development

## Contents

- [Building from source](#building-from-source)
- [Building Docker images](#building-docker-images)
- [Running locally](#running-locally)
- [Tests](#tests)
- [Playground](#playground)
- [SDK](#sdk)
- [Code formatting and linting](#code-formatting-and-linting)

## Building from source

Build all the service binaries (compiled for Linux):

```bash
make all
```

Or build individually:

```bash
make api                 # Public API gateway
make runner-docker       # Docker/sysbox runner
make runner-firecracker  # Firecracker runner
make runner-remote       # Remote runtime runner (make runner builds all three)
make daemon              # In-container HTTP daemon (static, CGO_ENABLED=0)
```

Binaries are written to `bin/`.

`make proto-volumestore` regenerates the volume store helper's gRPC code in `internal/api/volumestore/storepb` (protoc 35.1, protoc-gen-go v1.36.11, protoc-gen-go-grpc v1.6.2 on `PATH`).

The Go version is the `go` line in `go.mod`. GitHub workflows and the e2e VM setup scripts install exactly that version, so it also builds the golden-build `sandbox-daemon`; an older local Go fetches it automatically. The Dockerfiles pin the same patch version (`golang:1.27.5-bookworm`), so any bump of that line changes them too.

## Building Docker images

Build all images for the current architecture:

```bash
make docker-local
```

Cross-compile for a specific architecture:

```bash
make docker-amd64    # API + runners (Docker, Firecracker, remote) + sandbox + code base for linux/amd64
make docker-arm64    # API + runners (Docker, remote) + sandbox + code base for linux/arm64
```

Individual image targets are also available (e.g. `make docker-api-amd64`, `make docker-runner-arm64`, `make docker-sandbox-amd64`, `make docker-code-base-amd64`). The Firecracker runner is amd64-only and can be built with `make docker-firecracker-runner-amd64`.

## Running locally

Start the full stack (API + two runners) with Docker Compose. This bootstraps local mTLS certificates, builds images, and starts services with the correct platform overlay:

```bash
make up
```

The stack also serves [code sandboxes](API.md#code-sandboxes). The runners use the code base image, and `make up` publishes the e2e-only runtime volume (`e2e/code-runtime`) as the runtime of `n8n-js` version `0.0.0-e2e`. This runtime runs the `code` of `task.json` as an async function. It is not the n8n runtime:

```bash
curl -X POST http://localhost:8080/code/sandboxes -H "X-Api-Key: test" -H "Content-Type: application/json" \
  -d '{"name":"local-1","runtime":"n8n-js","runtimeVersion":"0.0.0-e2e","maxConcurrency":1,"memoryMb":512}'
echo '{"code":"return 1 + 1"}' > task.json
curl -N -X POST http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks -H "X-Api-Key: test" \
  -F 'spec={"taskId":"t_1","timeoutMs":30000};type=application/json' -F 'input=@task.json;filename=task.json'
```

Stop all services:

```bash
make down
```

Quick smoke test (create, exec, guest clock, resolv.conf, DNS, HTTPS, file write/read, bulk upload, delete, then a sandbox with `egress: public` and one with `egress: none` whose outbound traffic must be blocked, then a shared volume: publish with the admin key, attach twice, read, a write must fail, delete; and a second sandbox). The volume part is skipped against a service without a volume store; `SMOKE_REQUIRE_VOLUMES=1` makes that a failure. The output has six sections and ends with the result and time of each:

```bash
make smoke
```

Against a deployed environment, copy `scripts/smoke-sandbox.env.example` to
`scripts/smoke-sandbox.<env>.env` (gitignored) and run:

```bash
SMOKE_ENV=<env> sh scripts/smoke-sandbox.sh
```

The output is colored on a terminal. `NO_COLOR=1` turns the colors off. `FORCE_COLOR=1` turns them on when the output is piped.

## Tests

The [Task API v1 contract suite](../contract-tests/README.md) runs against the local stack with the test runtime published by `make up`. CI runs it on each PR, together with the [latest released suite](../contract-tests/README.md#ci).

Run Go unit tests:

```bash
make test
```

`make test` runs each `Fuzz...` test on its seed inputs only. To fuzz one:

```bash
go test ./internal/daemon -run '^$' -fuzz '^FuzzStreamLines$' -fuzztime 20s
```

The [Fuzz](../.github/workflows/fuzz.yml) workflow fuzzes every one for five minutes each night and uploads a failing input as an artifact. Put that file into the package's `testdata/fuzz/<test name>/` together with the fix, and `make test` checks it from then on.

The Postgres store and registry tests are behind the `integration` build tag and need a database. `make test-integration` runs them and fails when `SANDBOX_TEST_POSTGRES_HOST` is unset (`SANDBOX_TEST_POSTGRES_{PORT,USER,PASSWORD,DB,SSLMODE}` are optional). Use a throwaway database: the tests run the migrations and write runners and sandboxes that a running API would act on. CI runs them against `postgres:16-alpine`:

```bash
docker run -d --rm --name sandbox-test-postgres -e POSTGRES_PASSWORD=postgres -p 127.0.0.1:5432:5432 postgres:16-alpine
# -h: on first start the image runs a temporary server on the Unix socket only.
for i in $(seq 30); do docker exec sandbox-test-postgres pg_isready -h 127.0.0.1 -U postgres -q && break; sleep 1; done
SANDBOX_TEST_POSTGRES_HOST=127.0.0.1 SANDBOX_TEST_POSTGRES_PASSWORD=postgres make test-integration
```

The `local` volume store's tests run two stores on one directory, as two API instances. With `SANDBOX_TEST_VOLUME_LOCAL_DIRS`, two paths separated by a comma, they use those instead: two mounts of one NFS export, with `nosharecache` so each keeps caches of its own, and `lookupcache=positive`. The tests need Linux and a writable export:

```bash
mount -t nfs -o vers=4.1,nosharecache,lookupcache=positive server:/ /mnt/a
mount -t nfs -o vers=4.1,nosharecache,lookupcache=positive server:/ /mnt/b
SANDBOX_TEST_VOLUME_LOCAL_DIRS=/mnt/a,/mnt/b go test -count=1 -run 'Local' ./internal/api/volumestore/
```

Check that the code base image obeys its contract (user, directories, runtime registry path, libraries for Node.js, no Node.js). CI runs it on the amd64 image. On an arm64 machine:

```bash
make docker-code-base-arm64
bash scripts/test-code-base-image.sh n8n-code-base:latest-arm64
```

Run the full end-to-end suite (all topologies sequentially):

```bash
./e2e/run-all.sh
```

Run a single topology:

```bash
./e2e/run.sh              # Single runner + full Playwright suite
./e2e/run-no-runner.sh    # API only — expects POST /sandboxes to return 503
./e2e/run-two-runners.sh  # Two runners — placement routing per sandbox
```

Extra Playwright arguments can be appended (e.g. `./e2e/run-all.sh --grep pattern`).

`run-all.sh` runs `make docker-local` once. Per-topology scripts skip rebuilding when invoked from it (`E2E_SKIP_BUILD=1`). To rebuild before each phase, run topology scripts individually.

Idle-TTL, Postgres, multi-pod and Firecracker lanes: [e2e/README.md](../e2e/README.md).

## Playground

Start the browser-based testing UI at `http://localhost:5173`:

```bash
make playground
```

Run `make up` first. In the playground, use **General** to execute commands and browse files, or **Code** to open a sandbox by name and run tasks. The defaults use the local `n8n-js` test runtime.

## SDK

The TypeScript/JavaScript client library lives in `sdk/`. Run the full SDK pipeline:

```bash
make sdk    # install + build + typecheck + test
```

Individual targets:

```bash
make sdk-install      # pnpm install
make sdk-build        # pnpm build
make sdk-typecheck    # pnpm typecheck
make sdk-test         # pnpm test
make sdk-fmt          # Format with oxfmt
make sdk-fmt-check    # Check formatting
make sdk-lint         # Lint with oxlint
```

## Code formatting and linting

After modifying Go files, always run:

```bash
make fmt-check    # Check that all Go files are gofmt-formatted
make vet          # Run go vet on all packages
make lint         # Run golangci-lint on code changed since LINT_BASE (default origin/main)
```

`make lint` needs golangci-lint v2.15.0, the version that CI pins:

```bash
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
```

`.golangci.yml` sets the linters. Some linters apply only to the packages
that `.golangci.yml` lists. CI sets its own `LINT_BASE`. To check all code,
not only changed code, run `make lint LINT_BASE=`.

To auto-format:

```bash
make fmt
```

After modifying shell scripts, always run:

```bash
make shell-fmt-check    # Check that all shell scripts are shfmt-formatted
make shell-lint         # Run shellcheck on all shell scripts
```

To auto-format:

```bash
make shell-fmt
```

These need `shfmt` and `shellcheck` (`brew install shfmt shellcheck`). CI pins
shfmt v3.13.1 and shellcheck v0.11.0; older shellcheck releases report findings
that v0.11.0 has since dropped, so match the pinned version locally.
