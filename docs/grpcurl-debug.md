# Debugging gRPC with grpcurl

[`grpcurl`](https://github.com/fullstorydev/grpcurl) invokes gRPC methods from the command line. This repo keeps protos under `proto/runner/v1/runner.proto`.

Install (examples):

- macOS: `brew install grpcurl`
- Or download a release binary from the project’s GitHub releases page.

From the **repository root**, pass import path and proto file:

```bash
PROTO_IMPORT=.
PROTO_FILE=proto/runner/v1/runner.proto
```

## Runner: `SandboxControl` (unary)

The runner listens on `SANDBOX_RUNNER_CONTROL_GRPC_LISTEN_ADDR` (compose default advertise addresses: `n8n-sandbox-service-runner-dind-local-1:9091` and `n8n-sandbox-service-runner-dind-local-2:9091` on the Docker `sandbox` network). Compose does not publish port `9091`: run the commands from a container on that network, or publish the port and dial `localhost:9091`, a SAN of the control server certificate.

```bash
TLS_API_DIR=.tls/api
grpcurl \
  -import-path "$PROTO_IMPORT" -proto "$PROTO_FILE" \
  -cacert "$TLS_API_DIR/ca.crt" \
  -cert "$TLS_API_DIR/control-grpc-api-client.crt" \
  -key "$TLS_API_DIR/control-grpc-api-client.key" \
  -H "x-api-key: ${RUNNER_API_KEY:-runner-local-key}" \
  -d "{\"sandbox_id\":\"$(uuidgen | tr '[:upper:]' '[:lower:]')\",\"create_options_json\":\"{}\"}" \
  n8n-sandbox-service-runner-dind-local-1:9091 \
  runner.v1.SandboxControl/CreateSandbox
```

`create_options_json` is a JSON `CreateOptions` (`internal/runner/runtime`): `{}` for the defaults, `{"egress":"none"}` for no egress. Unknown values are `InvalidArgument`. The response echoes what was applied in `applied_create_options_json`; the API refuses a sandbox whose echo does not match.

`volumes` lists read-only volumes, `ext4` images for Firecracker, `tar`s for Docker: `{"volumes":[{"scope":"shared","sha256":"<hex>","size":<bytes>,"kind":"ext4","url":"https://…","mount_path":"/mnt/data","optional":true}]}`. A `tar` also carries what the API counted in it, which bounds its unpack: `{"volumes":[{"scope":"shared","sha256":"<hex>","size":<bytes>,"kind":"tar","url":"https://…","mount_path":"/mnt/data","tar":{"entries":<n>,"content_bytes":<n>,"decompressed_bytes":<n>}}]}` (`go run ./cmd/e2e-runnerctl tar-counts <tar>` prints the counts). Invalid volumes are `InvalidArgument`, an `ext4` size that isn't whole 512-byte sectors among them (rules: `ParseCreateOptions`). A runner that can't attach them refuses with `FailedPrecondition`: a runner of the other kind, a Firecracker runner asked for more volumes than its golden snapshot has drives, or a Docker runner that can't make its volume cache `nosuid,nodev`. The echo repeats each volume without its `url`, with `"attached"`, and a `"reason"` for an optional volume left out. The API checks the echo's egress and volumes; a runner that did not apply what the create asked for fails it with `502`.

Cordon a runner: it takes no new creates, and the API deletes its stopped sandboxes instead of waking them ([API.md](API.md#put-adminrunnersidcordon--delete-adminrunnersidcordon)), until it is uncordoned (`{"cordoned": false}`) or restarts. The API doesn't know who set such a cordon, so scaler keys can't change it. `runner_id` is optional; when set, a runner with another id refuses. `GetCordon` with `-d '{}'` reads the state.

```bash
grpcurl \
  -import-path "$PROTO_IMPORT" -proto "$PROTO_FILE" \
  -cacert "$TLS_API_DIR/ca.crt" \
  -cert "$TLS_API_DIR/control-grpc-api-client.crt" \
  -key "$TLS_API_DIR/control-grpc-api-client.key" \
  -H "x-api-key: ${RUNNER_API_KEY:-runner-local-key}" \
  -d '{"cordoned": true}' \
  n8n-sandbox-service-runner-dind-local-1:9091 \
  runner.v1.SandboxControl/SetCordon
```

`BuildVolume` is a bidirectional stream of tar and image bytes, which `grpcurl` is of little use for. From a checkout, `go run ./cmd/e2e-runnerctl build-volume <tar> <image>` calls it on a Firecracker runner (settings in `E2E_RUNNER_*` variables, see `cmd/e2e-runnerctl`).

The bootstrap script puts **both** compose runner hostnames in the **same** control server certificate SAN list, so one `control-grpc-server` cert works on every local runner.

## API: `RunnerRegistry` (bidirectional stream)

Registration uses a **bidirectional streaming** RPC (`Connect`), not a single unary call. `grpcurl` can be awkward here; prefer exercising registration by running a runner process or a small Go test client.

For a quick **TLS sanity check** that the API registry port answers with TLS (and requires client certificates), you can use `openssl` instead of `grpcurl`:

```bash
openssl s_client -connect localhost:9090 -servername n8n-sandbox-service-api-local -brief </dev/null
```

Adjust host, port, and `-servername` to match your deployment and the DNS SAN on the API registration server certificate.

## Listing services

With protos on disk:

```bash
grpcurl -import-path "$PROTO_IMPORT" -proto "$PROTO_FILE" list n8n-sandbox-service-runner-dind-local-1:9091
```

If the server has [gRPC reflection](https://grpc.io/docs/guides/reflection/) enabled (this service does not enable it by default), you can omit `-import-path` / `-proto` and use `grpcurl list HOST:PORT`.
