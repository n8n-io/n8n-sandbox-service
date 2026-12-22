# Remote runtime adapter guide

A runtime adapter is a gRPC service that you run next to your sandbox platform. `runner-remote` calls it over TLS 1.3 with a bearer token to create, stop, start and delete sandboxes. Each sandbox runs the n8n sandbox image. The runner reaches the daemon in it over HTTP, at the endpoint that the adapter returns, so the adapter never sees that traffic.

The contract is [`remoteruntime.proto`](../proto/remoteruntime/v1/remoteruntime.proto). It is experimental: `protocol_version` is 1, and the runner refuses any other value. This page gives the order to build in. [Remote runtime](remote-runtime.md) has the rules.

## What you build

| RPC | Smallest behaviour that works | What the runner relies on |
| --- | --- | --- |
| `GetInfo` | Return `protocol_version` 1, `stop_keeps` and `capacity_total`. | It is the health check. The runner is not ready until it works, and refuses an unset `stop_keeps`. |
| `CreateSandbox` | Start the image by digest. Return the daemon endpoint when the daemon's port accepts connections. | A repeat call with the same `sandbox_id` is safe, and is never refused for capacity. |
| `GetSandbox` | Return `RUNNING`, `STOPPED` or `GONE`. An unknown ID is `GONE`, not an error. | `GONE` or `NOT_FOUND` makes the runner forget the sandbox. |
| `StopSandbox` | Stop the sandbox. | Safe to repeat. The runner does not call it when `stop_keeps` is `NOTHING`. |
| `StartSandbox` | Start it, and return the endpoint and `kept` when the daemon's port accepts connections. | It succeeds for a running sandbox, and is never refused for capacity. |
| `DeleteSandbox` | Delete a running or stopped sandbox. | An unknown ID succeeds: a `NOT_FOUND` counts as a failed delete. |
| `ListSandboxes` | Return the sandboxes, stopped ones too, that have all the labels of the request. | The runner counts its sandboxes with it, and deletes them at start. |
| `PutVolume` | Leave it out. | The runner does not call it. |

Not supported yet: code sandboxes are refused. The runner sends only workspace sandboxes, and does not read `code_sandboxes` from `GetInfo`. It reads `mounts_volumes` at start.

With `mounts_volumes` true, `CreateSandbox` may carry volumes, and the adapter mounts them. The runner sends tar volumes only, and does not upload them yet: the adapter must already have each one. A volume that is not a tar is refused if it is required, and left out if it is optional. When the adapter answers `VOLUMES_MISSING`, a required volume fails the create, and the runner repeats it without the optional volumes that the adapter lacks. With `mounts_volumes` false, `CreateSandbox` carries none: the runner refuses a required volume and leaves out an optional one.

## The smallest working adapter

Build in this order. After step 5, an adapter whose stop deletes the sandbox is complete.

1. `GetInfo`: `protocol_version` 1. `stop_keeps` says what your stop keeps: `NOTHING`, `FILES` (not the processes) or `MEMORY` (files and processes). Set it even when a stop deletes. `capacity_total` is the most sandboxes that one runner has; 0 means the runner's `SANDBOX_RUNNER_CAPACITY_TOTAL` applies.
2. `CreateSandbox`:
   - Run exactly `image.digest` with the image's own entrypoint. Refuse another digest with `INVALID_ARGUMENT`.
   - Keep the `labels`, and apply the limits and the egress of the request.
   - Return `daemon_endpoint`. The runner then polls `/healthz` until it answers `200`.
3. `GetSandbox`.
4. `DeleteSandbox`.
5. `ListSandboxes`: filter by the labels. The runner always sends `runner_id`, and drops any sandbox without that label from your answer.
6. `StopSandbox` and `StartSandbox`, for a platform that keeps something on a stop. A platform whose stop deletes reports `NOTHING`: the runner then calls `DeleteSandbox` instead of `StopSandbox`, and a later request finds the sandbox gone.

## Rules that cost people time

- **Every call is safe to repeat per `sandbox_id`.** The runner repeats a call after `UNAVAILABLE` or `DEADLINE_EXCEEDED`. A create goes on after its deadline, and a repeat waits for it and returns its result. `DeleteSandbox` cancels a running create first, so the sandbox does not appear later.
- **Lock per `sandbox_id`, not for the whole adapter.** Calls for one ID can overlap: apply them one at a time. The state after is that of the last one applied, and a start after a stop starts the sandbox again. Only `DeleteSandbox` does not wait for a create: it cancels it. A create attempt gets 60 seconds, but `GetInfo`, `ListSandboxes` and `GetSandbox` get 5, and the runner is not ready while `GetInfo` fails. So a slow create must not block them, or the other IDs.
- **`kept` after a start.** Never report `UNSPECIFIED`: it fails the start. Report one of these:

  | Sandbox before the start | `kept` | What the runner does |
  | --- | --- | --- |
  | Stopped, and it kept what `stop_keeps` says | `stop_keeps` | Serves the request. |
  | Stopped, and less survived (for example a crash: files, no processes) | The lower value | Answers that request with `409 sandbox_restarted`. |
  | Stopped, and the files are gone | `NOTHING` | Deletes the sandbox and reports it gone. |
  | Running, never stopped | `MEMORY` | Serves the request. |
  | A repeat of a start, with no stop in between | The value of the first start | Acts as it did for the first start. |

- **The daemon endpoint.**
  - `base_url` is an absolute `http` or `https` URL, with an optional path prefix, and no credentials, query or fragment. It may use any port: the runner connects to what you return. The daemon in the image listens on 8081 (`--listen-addr :8081`), and the adapter keeps the image's command.
  - `headers` go with each request, only to the `base_url` they came with. A start can replace both. They must not hold `Host`, `Content-Type`, `Content-Length`, a hop-by-hop header or a `Proxy-` header. Never log them.
  - A `401`, `403` or redirect from `/healthz` fails the create, and a start.
  - A gateway in front of the daemons can require a client certificate from the runner. The runner settings for it, `SANDBOX_RUNNER_REMOTE_DAEMON_CA_FILE`, `_CERT_FILE` and `_KEY_FILE`, are in [Remote runtime](remote-runtime.md), and the runner then needs an `https` `base_url`.
- **Only the runner may reach the daemon.** Nobody authenticates to it, and sandbox code runs as its user. Close the port to everything else, with a private network or a network policy. A gateway must strip its own header before the sandbox.
- **Match what the runner sends.** Each create has the image reference and digest of `SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE`, the limits of `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT`, `_MEMORY_MB` and `_PIDS_MAX` (100, which is one core, 512 MiB and 256 by default), no disk limit, no `env`, and the label `runner_id` with the runner's ID. A platform with fixed templates must offer these, or refuse. Codes the runner understands:

  | Code | Meaning |
  | --- | --- |
  | `UNAVAILABLE`, `DEADLINE_EXCEEDED` | The runner repeats the call while its budget lasts. |
  | `RESOURCE_EXHAUSTED` with an `ErrorInfo` of domain `remote-runtime.n8n.io` and reason `CAPACITY_EXHAUSTED` | No room, nothing created. The runner refuses the sandbox for capacity. |
  | `NOT_FOUND` from `GetSandbox`, `StopSandbox` or `StartSandbox` | The sandbox is gone: the runner forgets it. |
  | Anything else, for example `INVALID_ARGUMENT` | Final. A failed create is followed by `DeleteSandbox`, so it must succeed for an ID that was never created. |

  `FAILED_PRECONDITION` with reason `VOLUMES_MISSING` is for volumes that the adapter lacks: the runner fails the create for a required one, and repeats it without the optional volumes that the adapter lacks. Keep tokens out of error messages: the runner logs them, and the API returns some.
- **A runner restart deletes its sandboxes.** The runner keeps no record of them. At start, and at shutdown, it lists the sandboxes with its `runner_id` label and deletes them. So `SANDBOX_RUNNER_ID` must be stable across restarts, and unique per runner: two runners with one ID delete each other's sandboxes, and a changed ID leaves the old sandboxes for nobody to delete.

## Connect the runner

Set the [remote variables](configuration.md#remote-runner-backend-config) and the [shared runner variables](configuration.md#shared-runner-config). Then check these:

- The adapter must speak TLS 1.3. Its certificate must be valid for the host in `SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR` and signed by the CA in `SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE`, the only CA the runner trusts.
- The token goes in the `authorization` metadata as `Bearer <token>`, and only over TLS. To authenticate the runner by certificate too, set `SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE` and `_KEY_FILE`.
- Pin the sandbox image by digest in `SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE`. `make docker-sandbox-amd64` builds it.
- On Kubernetes, run the runner as a StatefulSet. `SANDBOX_RUNNER_ID` defaults to the hostname, and a StatefulSet pod keeps its name.
- Build the runner image with `make docker-runner-remote-amd64` (or `-arm64`).

## Test your adapter

Call the adapter with any gRPC client that has the proto, TLS and the token. The last two rows need the runner. Skip the stop and start rows when `stop_keeps` is `NOTHING`. The rows that create two sandboxes need at least two free slots.

| Try | Expect |
| --- | --- |
| Create a sandbox. | An endpoint. `GET <base_url>/healthz` with the `headers` gives `200`. `GetSandbox` says `RUNNING`, and `ListSandboxes` with `runner_id` lists it. |
| Create the same ID again, also twice at once. | The same result, and one sandbox. With the adapter full, no capacity error. |
| Create two different IDs at once, with one slow. | Both succeed. The fast one does not wait. `GetInfo` answers within 5 seconds. |
| Call an unknown ID. | `GetSandbox`: `GONE`. Stop and start: `NOT_FOUND`. Delete: success. |
| Stop twice. | Both succeed. `GetSandbox` says `STOPPED`, and `ListSandboxes` still lists it. |
| Stop, start, then start again. | The first start returns `kept` of at most `stop_keeps`. The repeat returns the same value. |
| Start a sandbox that never stopped. | Success, with `kept` `MEMORY`. |
| Send a stop and a start at once. | One runs after the other. The state is that of the last one applied. |
| Delete twice. | Both succeed. `GetSandbox` says `GONE`. |
| Delete while a create runs. | The create fails or ends, and the sandbox is not there afterwards. |
| Create a sandbox through the runner. Delete it on your platform by hand, then send a request to it through the runner. | Your adapter log shows `GetSandbox` for that ID, answered `GONE`, and the client gets `404`. |
| Restart the runner with the same `SANDBOX_RUNNER_ID`, with sandboxes running. | The adapter sees `ListSandboxes` with `runner_id`, then a `DeleteSandbox` for each. Sandboxes with another `runner_id` stay. |

For a request to a running sandbox, the runner calls `GetSandbox` only when it cannot connect to the daemon. It passes on a status that your gateway answers itself, such as `404` or `502`, and it answers `404` for an ID it does not know. Neither reaches the adapter, so only the log line proves `GONE`.
