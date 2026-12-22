# Remote runtime

The remote runtime runs sandboxes on a platform you already trust, instead of Docker or Firecracker. You implement a small gRPC service, the runtime adapter, on your platform. `runner-remote` calls it to create, stop, start and delete sandboxes. The sandboxes run n8n's sandbox image, and the runner talks to the daemon in each one directly, so new features need no work in the adapter.

The remote runtime and its contract are experimental, and can still change in incompatible ways until they are marked stable.

The contract is [`proto/remoteruntime/v1/remoteruntime.proto`](../proto/remoteruntime/v1/remoteruntime.proto); its comments are normative. Its `go_package` points into `internal/` of this repository, so generate your own bindings from the proto file and set your own `go_package`.

## Run it

Build the image with `make docker-runner-remote-amd64` (or `-arm64`). It reads the [shared runner variables](configuration.md#shared-runner-config) and the [remote variables](configuration.md#remote-runner-backend-config): the adapter address, token and CA, an optional client certificate, and the sandbox image pinned by digest. Give each runner a stable, unique `SANDBOX_RUNNER_ID`: a restarted runner deletes the sandboxes with its ID, because it keeps no record of them. The default is the hostname, so use a StatefulSet. The adapter token is sent only over TLS 1.3.

Not supported yet: code sandboxes and required volumes are refused, and optional volumes are left out.

## Rules for the adapter

In addition to the proto:

- **Retries.** After `UNAVAILABLE` or `DEADLINE_EXCEEDED`, the runner repeats `CreateSandbox`, `GetInfo`, `ListSandboxes`, `GetSandbox`, `StopSandbox`, `StartSandbox` and `DeleteSandbox` while the budget of the call lasts (create 3 minutes, `GetInfo`, `ListSandboxes` and `GetSandbox` 10 seconds, stop, start and delete 2 minutes). An attempt has its own deadline: 60 seconds for a create, 5 for `GetInfo`, `ListSandboxes` and `GetSandbox`, 30 for a stop, a start or a delete. Every other code is final. A create that fails or runs out of budget is followed by `DeleteSandbox`, except one refused for capacity, which creates nothing.
- **Stop and start.** With `stop_keeps` `NOTHING`, a stop deletes the sandbox, and the next request finds it gone, so n8n creates a new one. Otherwise the runner calls `StopSandbox` and `StartSandbox` and compares `kept` with `stop_keeps`, where `NOTHING` keeps the least and `MEMORY` the most. `NOTHING` means the files are gone, so the runner calls `DeleteSandbox` (retried as above) and reports the sandbox gone. A delete that still fails is not repeated: the leftover counts toward capacity until the runner restarts, and a create of the same ID gets it back. Any other value below `stop_keeps` is a crash recovery: that request gets `409 sandbox_restarted`. A recovery that did not finish is reported again, because a repeated `StartSandbox` reports the first start's `kept`. Calls for one `sandbox_id` can overlap. Apply them one at a time. The state after is that of the last one applied, and a start after a stop starts the sandbox again. `GetInfo` must set `stop_keeps` even when a stop deletes: the runner does not use an adapter that leaves it unset.
- **A lost sandbox.** When the daemon of a sandbox does not answer, the runner calls `GetSandbox`. `GONE` or `NOT_FOUND` makes the runner forget the sandbox, so the client gets `404` and n8n creates a new one.
- **A create past its deadline** can go on, and a repeat waits for it. `DeleteSandbox` must cancel a running create first, so the sandbox does not appear afterwards. A repeat of an existing create changes nothing and is never refused for capacity.
- **Secrets.** Error messages must not contain tokens: the runner logs them, and the API returns some. `headers` of the daemon endpoint must not contain `Host`, `Content-Type`, `Content-Length`, a hop-by-hop header or a header that starts with `Proxy-`.
- **Daemon.** The daemon authenticates nobody, and sandbox code runs as its user, so make sure that only the runner can reach port 8081 of a sandbox, as the Docker and Firecracker runtimes do with their networks. The runner sends `headers` with each request, only to the `base_url` they came with: a start can replace both. It waits for `/healthz` after a create; a `401`, `403` or redirect (`3xx`) fails the create. Use `https` for `base_url` on a network you do not trust.
- **Image.** The adapter runs exactly the digest, with the image's own entrypoint, user 1000, no capabilities, `no-new-privileges`, the limits of the request, no IPv6, and `/home/user`, `/work`, `/tmp` and `/dev/shm` writable.
- **Tar rules** (for volumes, not used yet): unpack within the counts, read-only, and refuse absolute paths, `..`, hard links, devices and paths through an earlier symlink. A symlink may point anywhere.

## Fast creates

The contract does not say how an adapter stores files, so the create time is the adapter's: a create returns when port 8081 accepts connections, then the runner polls `/healthz` every 200 ms.

- **Storage.** The adapter chooses it and reports what a stop keeps in `stop_keeps`. Files on a disk that is local to the node make a create faster. A stop loses them only when the platform frees the node's storage on stop. Only then must the adapter save them in `StopSandbox` and restore them in `StartSandbox` (see Retries for the time these calls have). With `NOTHING`, a stop deletes the sandbox, so nothing has to outlive it. A network disk adds attach and mount time, and a copy of the image's `/home/user` when the disk hides it.
- **Sandboxes ready in advance.** For a workspace sandbox, `runner-remote` sends the same `CreateSandboxRequest` each time for one runner, except `sandbox_id` and `egress`: the same image, the same `resources` (`disk_bytes` is 0, no limit), `blocked_cidrs` only with `EGRESS_PUBLIC`, `labels` with only `runner_id`, and no `env` and no `volumes`. An adapter can start sandboxes ahead, one set for each egress mode, and hand one out at create. One that serves several runners keeps a set for each runner and each egress mode, so a runner never gets a sandbox with another runner's `runner_id` label or settings. An adapter must never hand out one that has run a request, and never the same one twice.
