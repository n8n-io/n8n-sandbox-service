# Sandbox Service API

All endpoints except `/healthz` and `/metrics` require the `X-Api-Key` header for authentication. `/metrics` is only exposed when `SANDBOX_API_METRICS_ENABLED=true` and is intended to be scraped over a private network; `SANDBOX_API_METRICS_LISTEN_ADDR` can move it to a port of its own, off the port that serves this API.

Every limit — requests in progress, quotas, sizes, timeouts, idle windows — is in [limits.md](limits.md).

### API keys and tenants

There are five key classes:

- `SANDBOX_API_KEYS` are admin keys. An admin key can create/list/delete any sandbox, manage tenants and mint tenant API keys via the admin API, and manage shared volumes.
- `SANDBOX_API_PROVISIONER_KEYS` are provisioner keys: `POST /admin/tenants`, `PATCH /admin/tenants/{id}` and `DELETE /admin/tenants/{id}` only, `403` everywhere else. Why the class exists and what it does not protect: [security-model.md](security-model.md#provisioner-keys).
- `SANDBOX_API_SCALER_KEYS` are scaler keys: `GET /admin/runners` and `PUT`/`DELETE /admin/runners/{id}/cordon` only, `403` on every other path ([security-model.md](security-model.md#scaler-keys)).
- `SANDBOX_API_VOLUME_PUBLISHER_KEYS` are volume publisher keys: the [shared volume](#shared-volumes) routes only, `403` on every other path ([security-model.md](security-model.md#volume-publisher-keys)).
- Tenant keys are minted by an admin (or returned when a tenant is created). A tenant key may only create sandboxes for that tenant and may only list/get/delete/proxy its own sandboxes. Self-hosted operators can ignore tenant APIs entirely and keep using the admin key.

Tenant keys are returned in plaintext once on create; only a hash is stored. Each API replica remembers a tenant key lookup for `SANDBOX_API_KEY_CACHE_TTL` (default `15s`), so a revoked key, or the key of a deleted tenant, can still be accepted by other replicas for up to that long.

### Request tracing

Every request carries a trace id through the API, the runner, and the runner's
sandbox lifecycle events. Clients may send a [W3C `traceparent`](https://www.w3.org/TR/trace-context/#traceparent-header)
header to join their own trace:

```
traceparent: 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01
```

The header is optional. A missing or malformed value is replaced with a freshly
generated trace context, and a value from a later spec version is reduced to the
fields above, so a caller cannot make the service log or relay content of their
choosing. The trace id is not returned in responses; it appears in the service's
log events. See [observability.md](observability.md).

---

## Error Response Format

```json
{
  "error": "string",
  "code": 400,
  "reason": "string"
}
```

`reason` is a stable machine-readable string and is present on some errors only. A body that the runner writes and the API passes on, such as a [per-sandbox `429`](#http-429--too-many-requests-in-progress), has `error` and `reason` but no `code`.

### HTTP 503 (transient) vs 502 (not retryable)

The API and runner use two buckets so clients (including the SDK) can decide **when to retry the same request** vs **when to change strategy** (e.g. create a new sandbox, fix routing, surface an error to the user).

- **503 Service Unavailable** — **Transient / retry**: overload, no capacity yet, network or upstream not ready, or the sandbox daemon is not reachable *for the moment* while the container is otherwise expected to be usable. Safe to back off and retry the same operation.
- **502 Bad Gateway** — **Not retryable as “wait and retry”**: the request does not make sense to repeat unchanged; fix state first (new sandbox, repair registry/routing, or handle the reported error). Examples: stored sandbox has **no runner HTTP base URL**, **delete** failed on the runner control plane, or the daemon refused the headers of its endpoint (a `401` from it).

### HTTP 429 — too many requests in progress

Two limits cap how many requests can be in progress at the same time. Neither is a rate.

- **Per tenant**, in the API: all of a tenant's keys together, counted on each API replica. Admin keys are not counted.
- **Per sandbox**, in the runner: exec and file requests, from all API replicas together.

Their sizes are `SANDBOX_API_MAX_INFLIGHT_PER_TENANT` and `SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX` in [configuration.md](configuration.md). A request over either is refused before it reaches the sandbox:

```
HTTP/1.1 429 Too Many Requests
Retry-After: 1

{"error":"too many requests in progress for this tenant","code":429,"reason":"tenant_request_limit"}
```

`reason` is `tenant_request_limit` or `sandbox_request_limit`; the per-sandbox body has no `code`. A stream counts until it ends, a create until the runner has finished it. Execution and task `DELETE`s have limits of their own, counted the same way: 16 per tenant and 4 per sandbox, so work can be cancelled while the others are full. Safe to retry after the delay.

### HTTP 409 `sandbox_restarted` — the sandbox came back without its memory

A sandbox whose guest crashed is recovered automatically by booting its existing filesystem. Files survive; everything that was in memory does not. The request that triggered the recovery waits for it, then fails with `409`, so the loss is reported once instead of silently:

```
HTTP/1.1 409 Conflict
X-Sandbox-Restarted: 1

{"error":"sandbox restarted after guest crash; state in memory was lost","reason":"sandbox_restarted"}
```

Retry once. The sandbox is already running when this arrives, so there is no `Retry-After` and nothing to wait for. Do not retry it silently: the point of the status is that the client learns its sandbox is not the one it left behind.

Match on `X-Sandbox-Restarted: 1`, which survives both proxy hops and is listed in `Access-Control-Expose-Headers` so browser clients can read it, or on the body's `reason`, the only field that tells this `409` from any other. Do not look for a `code` in it: the runner writes this body and the API proxies it through untouched, so unlike the shape above it carries `error` and `reason` only, and the integer status appears in the status line alone. Every request the crash stranded sees it, since one recovery serves them all. Later requests are ordinary `200`s, and `status` in `GET /sandboxes/{id}` stays `running` throughout.

What the client loses:

- Running processes. A dev server or worker started by an earlier execution is dead and nothing restarts it; its files remain, so relaunch it.
- Completed executions. History is in memory only, so `GET /sandboxes/{id}/executions/{exec_id}` returns `404 execution not found` even for a command that finished before the crash. `DELETE` of one returns `204` instead, since the crash already did what the delete asks for.
- Idempotency of a caller-supplied `exec_id`. Re-posting an id that ran before the restart runs the command again instead of returning the earlier result.
- Writes that had not reached the disk. On Firecracker the crash is a guest kernel panic, so it takes the guest page cache with it, and neither a shell redirect nor a write through the file routes flushes. A file written seconds before the crash can be missing or truncated where an older one is intact. Run `sync` in the sandbox if a write has to survive a crash it is racing.

An ordinary wake from an idle stop stays transparent: no `409`, no header. On the Sysbox runtime that wake costs the same three things, because a stopped container is started again rather than resumed; on Firecracker an idle stop snapshots the paused guest, so memory does survive it. The `409` is not what tells them apart — `status` is. An idle stop sets `status` to `stopped`, so a client can see it in `GET /sandboxes/{id}` and know what it lost, whereas a crash leaves `status` at `running`. The `409` exists for the case that has no other signal. An ephemeral sandbox never reaches `stopped`; it is deleted instead (see `ephemeral` under `POST /sandboxes`).

**404** `sandbox not found` — Unknown id, the sandbox is past its idle delete-after wake window (`SANDBOX_API_IDLE_DELETE_AFTER`, default `24h`; the idle-stop window for an ephemeral sandbox, see `POST /sandboxes`), the sandbox was stopped on a [cordoned](#put-adminrunnersidcordon--delete-adminrunnersidcordon) runner and the request would have woken it, or the runner no longer tracks the sandbox (delete or runner restart), or its platform lost it (remote runtime). On exec/file proxy routes, when the runner signals sandbox gone (`X-Sandbox-Gone: 1`), the API removes the store row so subsequent `GET /sandboxes/{id}` also returns 404. Other runner **404** responses (for example `execution not found` or missing file paths) do **not** delete the sandbox. Exec and file routes may return **503** or **502** from the runner after the API successfully reaches the runner; the API may return **503** `runner unavailable` before the runner is contacted.

---

## Endpoints

The `/sandboxes` routes answer `404` unless `SANDBOX_API_SANDBOX_KINDS` includes `general` (the default).

### GET /healthz

Health check. No authentication required.

**Response:** `200 OK`

```json
{"status": "ok"}
```

**Example:**

```bash
curl http://localhost:8080/healthz
```

---

### GET /metrics

Prometheus exposition of the API's metrics. Only mounted when `SANDBOX_API_METRICS_ENABLED=true`; bypasses `X-Api-Key` so a scraper can reach it. Firewall the listener or front it with a private LB.

Served on the port that serves this API unless `SANDBOX_API_METRICS_LISTEN_ADDR` names another one, in which case a dedicated listener serves it and this path is a `404` here. See [configuration.md](configuration.md#metrics).

Metric families include:

- `sandbox_http_requests_total{role,route,method,status}` — request counter; `route` is the matched route pattern (e.g. `/sandboxes/{id}`), not the raw path.
- `sandbox_http_request_duration_seconds{role,route,method}` — request latency histogram.
- `sandbox_sandbox_operations_total{role="api",operation,result}` — sandbox lifecycle ops (`create`, `delete`, `cordon_delete`).
- `sandbox_create_placements_total{role="api",result}` — how each create found a runner that did not refuse it for capacity: `first_choice`, or `retried` after a refusal; or found none: `exhausted` (every runner tried refused) or `no_runner` (none eligible). Whether the create then succeeded is in `sandbox_sandbox_operations_total`.
- `sandbox_sandboxes_active{role="api"}` — current sandbox count from the store.
- `sandbox_runners_registered{role="api"}` — runners registered with the API.
- `sandbox_tls_certificate_expiry_timestamp_seconds{role="api",path}` — expiry of each TLS certificate the API presents, by file.
- `go_*` and `process_*` — Go runtime and process collectors.

**Response:** `200 OK` with `Content-Type: text/plain; version=0.0.4`.

**Example:**

```bash
curl http://localhost:8080/metrics
# with SANDBOX_API_METRICS_LISTEN_ADDR=127.0.0.1:9100
curl http://127.0.0.1:9100/metrics
```

---

### GET /sandboxes

List sandboxes, ordered by creation time (newest first).

- Admin key: all sandboxes, or one owner's with `?tenant_id=`
- Tenant key: only sandboxes owned by that tenant

Sandboxes past their idle-delete window stay listed until the sweeper removes them, even though `GET /sandboxes/{id}` already returns `404` for them.

**Query parameters:**

- `tenant_id` (admin only) — a tenant UUID, or `__admin__` for sandboxes created with an admin key. An unknown tenant yields `[]`.

**Response:** `200 OK`

```json
[
  {
    "id": "uuid",
    "status": "string",
    "created_at": 1700000000,
    "last_active_at": 1700000000,
    "ephemeral": false,
    "egress": "public",
    "tenant_id": "uuid"
  }
]
```

`tenant_id` is the owning tenant, or `__admin__` for an admin-owned sandbox. A tenant key only ever sees its own id. `volumes` is as under [`POST /sandboxes`](#post-sandboxes).

**Errors:** `400` `tenant_id` is neither a UUID nor `__admin__`, or is given more than once, `403` `tenant_id` sent with a tenant key

**Examples:**

```bash
curl http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY"

# One tenant's sandboxes (admin key)
curl "http://localhost:8080/sandboxes?tenant_id=0f0e0d0c-0000-4000-8000-000000000001" \
  -H "X-Api-Key: ADMIN_KEY"
```

---

### POST /sandboxes

Create a sandbox. With no request body, the service generates a UUID. Callers may instead supply a lowercase UUID to create or reconnect to a deterministic sandbox:

```json
{
  "id": "550e8400-e29b-41d4-a716-446655440000"
}
```

If that ID still belongs to the caller and is within its idle-delete window, the existing sandbox is returned, or `409` if the request names an `egress` or `volumes` that differ from the sandbox's. If it has passed the window, the stale sandbox is deleted before the ID is reused. If the ID belongs to another tenant (or to admin when the caller is a tenant), the request fails with `409`.

Disconnecting before the response does not cancel a create a runner has accepted: if it succeeds, the sandbox is still created and tracked, and can be found by listing or by repeating the request with the same `id`. A disconnect after a runner refused it (below) ends the create with nothing created.

The sandbox goes to the eligible runner with the lowest reported `capacity_used`. A full runner refuses before creating anything, and the API tries the next one: up to three runners, none started more than 5 seconds after the first. Any other runner error ends the create with `500`. When every runner tried refuses, the answer is:

```
HTTP/1.1 503 Service Unavailable
Retry-After: 1

{"error":"sandbox runners are at capacity","code":503,"reason":"no_capacity"}
```

When no runner is eligible, it is the same except for `error`: `no sandbox runners are registered or available`. Either way nothing was created, so the request is safe to repeat even without an `id`. Match on `reason`.

**Request body fields** (all optional):

- `id` — lowercase UUID to create or reconnect to, as above.
- `ephemeral` (boolean, default `false`) — delete the sandbox, instead of stopping it, once it has been idle for `SANDBOX_API_IDLE_STOP_AFTER` (default `1h`; `SANDBOX_API_IDLE_DELETE_AFTER` when idle stop is disabled, never when both are `0`). It never reports `status: "stopped"`; once the window has passed, `GET`, exec and file requests return `404` and the sweeper removes it. Fixed at creation: reconnecting to an existing `id` keeps the value it was created with.

```json
{
  "ephemeral": true
}
```

- `egress` (string, default `"public"`) — outbound network policy. `"public"`: the internet, minus the [blocked destinations](security-model.md#guest-to-host-and-network). `"none"`: nothing leaves the sandbox, DNS included; the API still reaches it. `"bifrost"`: same network isolation as `"none"`, plus [a Bifrost relay](security-model.md#bifrost-egress) at `/run/bifrost.sock`. Requires a Docker runner with `SANDBOX_RUNNER_DOCKER_ENABLE_BIFROST=true`. If the selected runner lacks Bifrost support, the create returns HTTP `500`. Fixed at creation: a reconnect to an existing `id` that names a different mode is refused with `409`, so a caller asking for `"none"` never gets an open sandbox back.
- `volumes` (array) — read-only [shared volumes](#shared-volumes) to attach, at most 8:

```json
{
  "volumes": [
    {"name": "n8n-assistant-2.45.5", "mount_path": "/mnt/assistant", "optional": true},
    {"digest": "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "mount_path": "/mnt/tools"}
  ]
}
```

  - `name` or `digest`, exactly one. Tenant and admin keys may attach any shared volume.
  - `mount_path`: absolute and clean, below `/mnt/`, at most 255 bytes. Two volumes can't share a path or sit one below the other, and one volume can't be attached twice.
  - `optional` (default `false`): a required volume the sandbox can't have fails the create, and nothing is created. An optional one is left out, and the response says why.
  - Fixed at creation: the sandbox keeps the versions it got, also across stop and wake. A reconnect that names `volumes` must name the same ones, in any order, by name or digest, with the same `mount_path` and `optional`, or gets `409` `sandbox_settings_mismatch`.
  - A service from before volumes answers `400` to a create that names them.

Unknown fields return `400`.

With a tenant key, the sandbox is owned by that tenant and counts toward the tenant's `max_sandboxes` quota (`403` when exceeded). With an admin key, the sandbox is stored with `tenant_id` `__admin__` (admin-owned; not visible to tenant keys; admins see all sandboxes in list).

The quota holds under concurrent creates. Before the runner call, each API pod counts the tenant's saved sandboxes plus its own creates still in progress, so on one pod no create past the quota reaches a runner while the quota stays the same. The quota is checked again when the sandbox is saved, where a tenant's creates are counted one at a time. That check catches a burst spread over several API pods and a quota lowered during a create. A create refused there was already made on a runner; the API deletes it there before the `403`, and if that delete fails, the sandbox stays on the runner untracked. Either way the tenant can briefly hold more sandboxes on runners than its quota.

Resource limits (memory, CPU, process count) are configured on the runner via environment variables.

**Response:** `201 Created` for a new sandbox, or `200 OK` when returning an existing caller-supplied sandbox

```json
{
  "id": "uuid",
  "status": "string",
  "created_at": 1700000000,
  "last_active_at": 1700000000,
  "ephemeral": false,
  "egress": "public",
  "tenant_id": "uuid",
  "volumes": [
    {"name": "n8n-assistant-2.45.5", "digest": "sha256:9f86…0a08", "scope": "shared", "mount_path": "/mnt/assistant", "optional": true, "attached": true},
    {"name": "n8n-knowledge-x", "mount_path": "/mnt/knowledge", "optional": true, "attached": false, "reason": "not_found"}
  ]
}
```

`volumes` lists the volumes the create asked for, in request order, and is left out for a sandbox without any. `scope` is left out for a volume that wasn't found. `reason` says why a volume with `attached: false` was left out; treat a reason not listed here as left out too:

| `reason` | Meaning |
| --- | --- |
| `not_found` | No ready shared volume with this name or digest |
| `no_image` | Published before the service built images, so its runners can't attach it |
| `too_large` | With the required volumes and the optional ones before it, over the [size limit](limits.md#sandbox-volumes) |
| `store_unavailable` | The volume store issued no download link for it |
| `cache_full`, `timeout`, `download`, `unpack` | The runner could not get it in time, or at all; a timed-out download goes on for later sandboxes |
| `drive`, `mount_point`, `mount` | The sandbox could not mount it |
| `error` | Anything else |

**Errors:** `400` invalid request body, supplied id, `egress` value or `volumes` entry (the message names the entry), `403` tenant sandbox quota exceeded (when creates on other API pods filled it first, the runner create is rolled back), `409` if the supplied id is owned by another tenant/admin, exists with a different `egress` than requested, or the tenant was deleted before the sandbox row could be stored (runner create is rolled back), `409` `sandbox_settings_mismatch` if it exists with other volumes, `422` `volume_not_found`, `volume_no_image` or `volume_too_large`: a required volume is left out for that `reason`, nothing created, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `500` the runner refused the volumes, as when `SANDBOX_API_VOLUME_BUILD` doesn't match it, or a required volume failed on it, `502` stale sandbox cleanup failed, or the runner did not confirm the requested `egress` or volumes (runner create is rolled back; a runner from before egress modes only serves `public`, one from before volumes attaches none), `503` `no_capacity`: no runner is eligible or has room (see above), `503` `volume_store_unavailable`: no download link for a required volume, nothing created

**Examples:**

```bash
# Server-generated ID
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY"

# Caller-supplied deterministic ID
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"id":"550e8400-e29b-41d4-a716-446655440000"}'

# Ephemeral
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"ephemeral":true}'

# No egress
curl -X POST http://localhost:8080/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"egress":"none"}'
```

---

### GET /sandboxes/{id}

Get sandbox details.

This is a read-only status check: it does not update `last_active_at` or extend idle timers. Only proxied traffic (exec, files, etc.) counts as activity, and only when the sandbox actually serves it — a request that fails with **502** or **503** leaves `last_active_at` and `status` untouched, so retrying against a broken sandbox cannot hold it open past its idle timers. A **4xx** still counts, since the sandbox was reachable and rejected the request — except a runner sandbox-gone **404**, which never counts as activity even if removing the store row fails. A response counts until it ends, for at most `SANDBOX_API_MAX_RESPONSE_ACTIVITY` (default `30m`), so, while the API can write to its database, a sandbox is not stopped under an exec stream that is open for less than that, once the stream's first write has landed.

Each API replica writes `last_active_at` every `SANDBOX_API_ACTIVITY_WRITE_INTERVAL` (default `5s`), so it can trail the last request by up to twice that; the idle stop window and the `404` fence are extended by that much, deletes by twice that ([how](architecture.md#sandbox-activity)). A wake asks for a write at once rather than at the next interval, so `status` reads `running` as soon as that write lands.

**Path Parameters:**
- `id` — Sandbox UUID

**Response:** `200 OK`

```json
{
  "id": "uuid",
  "status": "string",
  "created_at": 1700000000,
  "last_active_at": 1700000000,
  "ephemeral": false,
  "egress": "public",
  "tenant_id": "uuid"
}
```

`status` is `running` or `stopped`; an ephemeral sandbox is only ever `running`. `egress` is the mode the sandbox was created with. `tenant_id` is the owner, `__admin__` for an admin-owned sandbox. `volumes` is as under [`POST /sandboxes`](#post-sandboxes).

**Errors:** `400` invalid id, `404` not found

**Example:**

```bash
curl http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000 \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### DELETE /sandboxes/{id}

Delete a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Response:** `204 No Content`

**Errors:** `400` invalid id, `404` sandbox not found (unknown id, already deleted, or not owned by the caller — same status as `GET` so tenants cannot probe cross-tenant existence)

**Example:**

```bash
curl -X DELETE http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000 \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### POST /sandboxes/{id}/executions

Execute a command in a sandbox. The command runs in a **daemon-side execution** whose
lifetime is independent of the HTTP stream — disconnecting only stops the event stream,
it does not kill the process; cancel with `DELETE /sandboxes/{id}/executions/{exec_id}`
(the SDK does this when `signal` fires). Response is streamed as newline-delimited JSON.

**Path Parameters:**
- `id` — Sandbox UUID

**Request Body:**

```json
{
  "command": "echo hello",
  "env": {"KEY": "value"},
  "workdir": "/home",
  "timeout_ms": 300000,
  "exec_id": "client-generated-uuid"
}
```

| Field              | Type              | Required | Default        |
|--------------------|-------------------|----------|----------------|
| `command`          | string            | yes      |                |
| `env`              | map[string]string | no       | `{}`           |
| `workdir`          | string            | no       | `""`           |
| `timeout_ms`       | int64             | no       | `300000` (5m)  |
| `exec_id`          | string            | no       | generated UUID |

`timeout_ms` may not exceed `SANDBOX_RUNNER_MAX_EXEC_TIMEOUT` ([configuration.md](configuration.md#shared-runner-config)); a larger value gets `400` naming the maximum.

The command is always executed via `/bin/sh -c` so that shell features (tilde expansion,
pipes, redirects, etc.) work consistently.

`env` accepts an object of key-value pairs: `{"KEY": "VALUE"}`.

**Sandbox environment.** A command starts with `HOME=/home/user` and this `PATH`:

```
/home/user/venv/bin:/home/user/.npm-global/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
```

`env` layers on top, so a supplied `PATH` replaces this one.

A sandbox has no root and no `sudo`, so `apt-get` does not work. Install packages
unprivileged instead. Each command below writes only under `/home/user`:

| To install | Run |
| --- | --- |
| A PyPI package | `pip install <name>` — `python3` and `pip` come from the virtual environment at `/home/user/venv` |
| A global npm package | `npm install -g <name>` — writes to `/home/user/.npm-global`, whose `bin` is on `PATH` |
| A project npm package | `npm install <name>` in the project directory |

The image carries a C and C++ compiler, `make` and the Python headers, so a
source build works too. It carries no other library's development headers, and a
sandbox cannot add them.

The image also carries `jq`, `zip`, `unzip`, `file`, `tree` and `poppler-utils`,
and the Python packages `openpyxl`, `python-docx`, `python-pptx`, `pypdf` and
`pillow` in the virtual environment.

`exec_id`, when provided, sets the execution identifier. If an execution with that ID
already exists, the response follows it instead of starting a new command. This lets the
client define the ID upfront and resume even if the initial connection drops before any
events are received. If omitted, the server generates a UUID.

**Response:** `200 OK` — `Content-Type: application/x-ndjson`

**Response Headers:**
- `X-Exec-Id` — The execution identifier (either the client-supplied `exec_id` or the server-generated UUID). Useful for resuming via the GET endpoint if the stream disconnects before the `started` event arrives.

Stream of JSON objects, one per line. The first event is always a `started` event:

```jsonl
{"seq": 0, "type": "started", "exec_id": "a1b2c3d4-..."}
{"seq": 1, "type": "stdout", "data": "hello\n"}
{"seq": 2, "type": "stderr", "data": "warning: ..."}
{"seq": 3, "type": "exit", "exit_code": 0, "success": true, "execution_time_ms": 42, "timed_out": false, "killed": false}
```

All events include a monotonically increasing `seq` number. The `started` event provides
the `exec_id` needed for the resume and cancel endpoints.

Each `stdout` and `stderr` event usually holds one line. An output line longer than 64 KiB
is sent as several events, and only the last one ends with `\n`. `stdout` and `stderr`
events can interleave, so append the `data` of each event to a separate buffer for its
`type`.

The `exit` event includes:
- `success` — `true` when `exit_code == 0`
- `execution_time_ms` — wall-clock execution time in milliseconds
- `timed_out` — `true` if the process was killed due to timeout
- `killed` — `true` if the process was terminated by a signal

The runner retries mid-stream disconnects from the daemon transparently (resume via the
daemon's `GET /executions/{exec_id}?follow=true&after=<seq>`, up to 3 retries with
exponential backoff from 50 ms). If those retries are exhausted the response body simply
ends; the status line was already `200 OK`, so **a stream that ends without an `exit` or
`error` event has not completed** — treat it as a failure, not an empty result. The same
applies when the client↔API connection drops.

Recovery is the client's job: the execution outlives the stream, so reconnect with
`GET /sandboxes/{id}/executions/{exec_id}?after=<last seq>&follow=true`. The SDK does this
automatically (up to 10 attempts, 250 ms apart) and throws `SandboxServiceError` if the
execution still has not produced an `exit` event.

Events are kept in a bounded buffer (16 MiB per execution; completed executions are
retained for 10 minutes — see `SANDBOX_EXEC_*` in [configuration.md](configuration.md#sandbox-daemon)).
When the buffer is exhausted, old events are discarded and stale resume requests return `410 Gone`.

**Errors:** `400` invalid id, missing command or `timeout_ms` above the maximum, `404` sandbox not found, `410` if execution exists but history is no longer retained, `429` too many requests in progress (see [HTTP 429](#http-429--too-many-requests-in-progress)). Transient failures use **503**; **502** means the sandbox is not usable without a client-side change — see [HTTP 503 (transient) vs 502 (not retryable)](#http-503-transient-vs-502-not-retryable).

**Example:**

```bash
curl -X POST http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"command": "echo hello", "timeout_ms": 10000}'
```

---

### GET /sandboxes/{id}/executions/{exec_id}

Resume or replay an execution stream. Use this to reconnect after a transient
stream disconnect without re-executing the command.

**Path Parameters:**
- `id` — Sandbox UUID
- `exec_id` — Execution ID (from the `started` event)

**Query Parameters:**
- `after` — Sequence number; only events with `seq > after` are returned (default: all events)
- `follow` — `true` to keep the stream open until the command finishes (default: `false`)

When `follow=false`, the endpoint returns retained events as a one-shot snapshot.
When `follow=true`, it streams events until an `exit` or `error` event is sent,
or the client disconnects.

**Response:** `200 OK` — `Content-Type: application/x-ndjson`

Same NDJSON event format as `POST /sandboxes/{id}/executions`.

**Errors:** `400` invalid parameters, `404` execution not found, `410` requested history is no longer retained, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
# Resume from sequence 5
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions/a1b2c3d4-...?after=5&follow=true" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### DELETE /sandboxes/{id}/executions/{exec_id}

Delete an execution. Kills the running process (if still active) and immediately
removes the execution state from memory. After deletion, the execution can no
longer be resumed or queried. The operation is idempotent — deleting a
nonexistent execution returns `204`.

This is the one sandbox route that never wakes a stopped sandbox. An execution
lives only in the guest's memory, so a sandbox that is stopped, or that was
restarted after a crash, has already lost it and the runner answers `204` without
starting anything. It therefore never returns `409 sandbox_restarted` either, and
never spends the one restart report a crash gets — that report is kept for the next
request a client actually reads. The SDK relies on this: it deletes an execution in
the background after every command and discards the answer.

**Path Parameters:**
- `id` — Sandbox UUID
- `exec_id` — Execution ID (from the `started` event)

**Response:** `204 No Content`

**Errors:** `400` invalid id, `404` sandbox not found, `429` past this route's own limits (see [HTTP 429](#http-429--too-many-requests-in-progress)), `503` if the sandbox does not answer within 10 seconds

**Example:**

```bash
curl -X DELETE http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions/a1b2c3d4-... \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### GET /sandboxes/{id}/files

List files in a sandbox directory.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Directory path (default: `/`)
- `recursive` — `true` to list recursively (default: `false`)
- `extension` — Filter by file extension, e.g. `.ts` (default: none)

**Response:** `200 OK`

```json
[
  {
    "name": "file.txt",
    "size": 1024,
    "is_dir": false,
    "type": "file",
    "mod_time": "2024-01-01T00:00:00Z"
  }
]
```

**Errors:** `400` invalid id, or `path` is not a directory when `recursive` is not `true`, `404` directory not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home&recursive=true&extension=.ts" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### GET /sandboxes/{id}/files/content

Download a file from a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File path (required)

**Response:** `200 OK` — `Content-Type: application/octet-stream`

Raw file contents.

**Errors:** `400` invalid id, missing path or path is a directory, `404` file not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/content?path=/home/user/file.txt" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -o file.txt
```

---

### PUT /sandboxes/{id}/files

Upload (write) a file to a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Destination file path (required)
- `overwrite` — `false` to prevent overwriting existing files (default: `true`)

**Request:**
- `Content-Type: application/octet-stream`
- Body: raw file contents
- Max size: 10 MB (configurable via `SANDBOX_API_MAX_FILE_BYTES`)

**Response:** `200 OK`

**Errors:** `400` invalid id, missing path or path is a directory, `409` file exists (when `overwrite=false`), `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X PUT "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home/user/file.txt" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/octet-stream" \
  --data-binary @local-file.txt
```

---

### POST /sandboxes/{id}/files/archive

Write many files in one request from a tar archive, plain or gzip-compressed. Parent directories are created and existing files are overwritten, as with `PUT /sandboxes/{id}/files`.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Directory to unpack into (required); created if missing

**Request:**
- `Content-Type: application/x-tar` or `application/gzip`; gzip is recognised from the body, not the header
- Body: a tar archive whose entry paths are relative to `path`
- Max size: 10 MB, compressed (configurable via `SANDBOX_API_MAX_FILE_BYTES`)

Only regular files and directories are accepted. An entry with an absolute path or a `..` component, a link, device, FIFO or sparse file, or a path that resolves outside `path` (for example through a symlink already in the sandbox) is refused with `400` naming the entry. Modes, owners and times in the archive are ignored: new files get `0644` and new directories `0755`, while existing ones keep theirs, as with `PUT /sandboxes/{id}/files`.

Entries are written in order. The first one that fails stops the request, and the entries before it stay written. Only the sandbox's disk limits how much an archive unpacks to, as for any other write.

**Response:** `200 OK` with the number of regular files written and their total size.

```json
{"files": 150, "bytes": 123456}
```

**Errors:** `400` invalid id, missing path, path is not a directory, unreadable archive or refused entry, `404` sandbox not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
tar -czf - -C ./kb . | curl -X POST "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/archive?path=/home/user/kb" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/gzip" \
  --data-binary @-
```

---

### POST /sandboxes/{id}/files

Append data to a file in a sandbox. Creates the file if it doesn't exist.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File path (required)

**Request:**
- `Content-Type: application/octet-stream`
- Body: raw data to append
- Max size: 10 MB (configurable via `SANDBOX_API_MAX_FILE_BYTES`)

**Response:** `200 OK`

**Errors:** `400` invalid id, missing path or path is a directory, `404` path not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home/user/log.txt" \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/octet-stream" \
  --data-binary "new log line\n"
```

---

### DELETE /sandboxes/{id}/files

Delete a file or directory from a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File or directory path (required)
- `recursive` — `true` to remove non-empty directories (default: `false`)
- `force` — `true` to ignore "not found" errors (default: `false`)

**Response:** `204 No Content`

**Errors:** `400` invalid id, missing path or a parent in `path` is not a directory, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X DELETE "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files?path=/home/user/dir&recursive=true&force=true" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### POST /sandboxes/{id}/files/copy

Copy a file or directory within a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Request Body:**

```json
{
  "src": "/home/user/file.txt",
  "dest": "/home/user/file-copy.txt",
  "recursive": false,
  "overwrite": false
}
```

| Field       | Type   | Required | Default |
|-------------|--------|----------|---------|
| `src`       | string | yes      |         |
| `dest`      | string | yes      |         |
| `recursive` | bool   | no       | `false` |
| `overwrite` | bool   | no       | `false` |

**Response:** `200 OK`

**Errors:** `400` invalid id, missing src/dest, `dest` has a file as a parent or `src` and `dest` are a directory and a file, `404` source not found, `409` destination exists, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/copy \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"src": "/home/file.txt", "dest": "/tmp/file.txt", "overwrite": true}'
```

---

### POST /sandboxes/{id}/files/move

Move (rename) a file or directory within a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Request Body:**

```json
{
  "src": "/home/user/old.txt",
  "dest": "/home/user/new.txt",
  "overwrite": false
}
```

| Field       | Type   | Required | Default |
|-------------|--------|----------|---------|
| `src`       | string | yes      |         |
| `dest`      | string | yes      |         |
| `overwrite` | bool   | no       | `false` |

**Response:** `200 OK`

**Errors:** `400` invalid id, missing src/dest, `dest` has a file as a parent or `src` and `dest` are a directory and a file, `404` source not found, `409` destination exists, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/files/move \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"src": "/home/old.txt", "dest": "/home/new.txt"}'
```

---

### POST /sandboxes/{id}/mkdir

Create a directory in a sandbox.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — Directory path (required)
- `recursive` — `true` to create parent directories as needed (default: `false`)

**Response:** `201 Created`

**Errors:** `400` invalid id, missing path or a parent in `path` is not a directory, `409` directory already exists, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl -X POST "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/mkdir?path=/home/user/newdir&recursive=true" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

### GET /sandboxes/{id}/stat

Get file or directory metadata.

**Path Parameters:**
- `id` — Sandbox UUID

**Query Parameters:**
- `path` — File or directory path (required)

**Response:** `200 OK`

```json
{
  "name": "file.txt",
  "path": "/home/user/file.txt",
  "type": "file",
  "size": 1024,
  "created_at": "2024-01-01T00:00:00Z",
  "modified_at": "2024-01-01T00:00:00Z"
}
```

`exists()` can be derived: a `200` means the file exists, a `404` means it doesn't.

**Errors:** `400` invalid id, missing path or a parent in `path` is not a directory, `404` file not found, `429` [too many requests in progress](#http-429--too-many-requests-in-progress)

**Example:**

```bash
curl "http://localhost:8080/sandboxes/550e8400-e29b-41d4-a716-446655440000/stat?path=/home/user/file.txt" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

## Code sandboxes

Sandboxes for the code execution. Admin and tenant keys; provisioner and scaler keys get `403`, and a missing or unknown key gets `401`. With an admin key the sandbox is owned by `__admin__`, a single tenant for all admin keys.

The `/sandboxes` routes do not serve code sandboxes: they answer `404` for a code sandbox's id, leave code sandboxes out of `GET /sandboxes`, and `POST /sandboxes` answers `409` for an id a code sandbox has.

### POST /code/sandboxes

Return the current code sandbox of a name, or create one. The client picks the name and the service picks the `id`.

```json
{
  "name": "550e8400-e29b-41d4-a716-446655440000",
  "group": "abc:e:42",
  "runtime": "n8n-js",
  "runtimeVersion": "2.42.0",
  "maxConcurrency": 2,
  "memoryMb": 512,
  "idleTimeoutMs": 30000,
  "maxAgeMs": 60000
}
```

**Request body fields:**

- `name` (required) — 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `.`, `_`, `:` and `-`, not only dots. A name points to at most one current sandbox per tenant. Other tenants can use the same name.
- `group` (optional) — follows the rule of `name`. Left out or empty means no group. [`DELETE /code/sandbox-groups/{group}`](#delete-codesandbox-groupsgroup) deletes the sandboxes of a group.
- `runtime` (required) — `n8n-js` or `n8n-python`.
- `runtimeVersion` (required) — up to 64 characters from `A-Z`, `a-z`, `0-9`, `.`, `+` and `-`. The last character is a letter or a digit.
- `maxConcurrency` (required) — number of lanes, greater than `0` and at most `SANDBOX_API_CODE_MAX_CONCURRENCY`. A lane runs one task at a time.
- `memoryMb` (required) — at least `64` and at most `SANDBOX_API_CODE_MAX_MEMORY_MB`. The memory limit of the sandbox. A value over the maximum of the runner (`SANDBOX_RUNNER_CODE_MAX_MEMORY_MB`) fails with `502`.
- `idleTimeoutMs` (optional) — `0` or more and at most `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT`; `0` or left out uses the service's ephemeral idle window. A positive timeout overrides that window even when idle stop and delete are disabled. Tasks and output downloads count as [activity](architecture.md#sandbox-activity).
- `maxAgeMs` (optional) — `0` or more; `0` or left out means not set.

The maximums are in [limits](limits.md#sizes). The service refuses a value over a maximum with `400`. It does not lower the value. A maximum applies when a sandbox is created: a create that returns the current sandbox of the name does not check it.

The service attaches the [runtime volume](code-runtime-volume.md) of `runtime` and `runtimeVersion` to the sandbox. If no such volume is published, the create fails with `422` and nothing is created.

Unknown fields return `400`. The service applies `runtime`, `runtimeVersion`, `memoryMb` and `idleTimeoutMs`. It checks and stores `maxConcurrency` and `maxAgeMs`, but does not apply them yet. The CPU limit comes from the runner configuration. Every code sandbox has egress `none` and is ephemeral (see `POST /sandboxes`).

The API serves the `/code/sandboxes` routes only when `SANDBOX_API_SANDBOX_KINDS` has `code`, and the `/sandboxes` routes only when it has `general`; the other routes answer `404`. Runners create code sandboxes only when `SANDBOX_RUNNER_SANDBOX_KINDS` has `code` ([configuration](configuration.md#shared-runner-config)).

A create for a name that already has a current sandbox returns that sandbox with `200` if the settings are equal. If any setting differs, it returns `409` with reason `sandbox_settings_mismatch`. `group` is not a setting: a create with another `group`, or without one, returns the current sandbox, and that sandbox keeps its group. Concurrent creates of one name with equal settings get the same sandbox. A concurrent create with other settings gets `409` if the first create succeeds. If the first create fails, it runs with its own settings. If two API replicas create it at the same time, the one saved second is deleted from its runner. A sandbox past its idle window is deleted, and the name gets a new sandbox. While the API waits for possible [activity writes](architecture.md#sandbox-activity) from another replica, a create for that name returns `503` with `Retry-After` set to the remaining whole seconds until deletion is safe. With default settings and a 30 s idle timeout, a create after 60 s of inactivity returns `Retry-After: 5`. If a write refreshes the sandbox before the retry, the API reuses it instead.

With a tenant key, the sandbox counts toward the tenant's `max_sandboxes` quota. Placement and the `503` `no_capacity` answer work as for `POST /sandboxes`.

**Response:** `201 Created` for a new sandbox, `200 OK` for the current sandbox of the name

```json
{
  "id": "uuid",
  "name": "550e8400-e29b-41d4-a716-446655440000",
  "created": true,
  "state": "ready",
  "limits": { "maxConcurrency": 1, "memoryMb": 512, "idleTimeoutMs": 30000 }
}
```

- `limits` — the limits the sandbox runs with. `memoryMb` is the value of the request. `maxConcurrency` is `1`. `idleTimeoutMs` is the effective [idle window](limits.md), `0` for none.

**Errors:** `400` invalid request body, or a limit over its maximum, `401` missing or unknown API key, `403` provisioner or scaler key, or tenant sandbox quota exceeded, `409` `sandbox_settings_mismatch` or tenant deleted, `422` `runtime_volume_not_found`, `runtime_volume_no_image` or `runtime_volume_too_large`: the sandbox cannot have its runtime volume for that `reason` (as for a required volume of [`POST /sandboxes`](#post-sandboxes), with the prefix `runtime_`), nothing created, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `502` the runner does not support code sandboxes, the runner refused the settings (its maximum memory is below the maximum of the API, or it is from before runtime volumes), the runner did not confirm egress `none` or the runtime volume, or deleting a sandbox past its idle window failed, `503` `no_capacity`, `runtime_volume_store_unavailable`: no download link for the runtime volume (retry), the runner is not ready for code sandboxes (retry), or the name moved to another sandbox during the create (retry)

**Example:**

```bash
curl -X POST http://localhost:8080/code/sandboxes \
  -H "X-Api-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"scope-1","runtime":"n8n-js","runtimeVersion":"2.42.0","maxConcurrency":2,"memoryMb":512}'
```

### POST /code/sandboxes/{id}/tasks

Runs a task in a code sandbox. The service sends the request body to the code daemon in the sandbox. It sends the events of the daemon back as an `application/x-ndjson` stream. The daemon defines the format of the body and of the events.

The spec must set `timeoutMs`, the execution timeout of the task in milliseconds. A missing, zero or negative value gets `400`. A value above [`CODE_DAEMON_MAX_TASK_TIMEOUT`](configuration.md#code-daemon) (default 1 min) is lowered to it. A task that runs too long ends with an `error` event with code `timeout`.

Closing the stream before the terminal event cancels the task, like [`DELETE`](#delete-codesandboxesidtaskstaskid). A cancelled task ends with an `error` event with code `cancelled`. A task that finishes before it stops sends its result instead. At a timeout or a cancel, the daemon asks the shared runtime of the sandbox to stop the task. If the runtime confirms it, the other tasks and later tasks run as before. If the runtime does not stop the task in 5 s, the daemon stops the runtime at once, and its other tasks end with code `crashed`. The daemon does not restart the runtime, so all later tasks in the sandbox fail. To run more tasks, delete the sandbox and create a new one.

By default, the input files can be at most 64 MiB in total ([limits](limits.md)). The body must arrive in 30 s ([time limits](limits.md#time-limits-on-requests)). An open request counts toward the [in-progress limits](#http-429--too-many-requests-in-progress) and keeps the sandbox active.

**Errors:** `400` invalid id or body too large, `401` missing or unknown API key, `403` provisioner or scaler key, `404` no code sandbox with this id for the caller, or the sandbox was idle too long, draining or not, `410` the sandbox is draining and takes no new task (a create for its name gives a new sandbox; the service deletes a draining sandbox when its drain deadline is passed), `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `502` no runner for the sandbox, or the daemon refused the headers of its endpoint, `503` runner or daemon not available. The daemon sends all other statuses. Over HTTP/1, an error can arrive before the upload ends. The service then closes the connection.

**Example:**

```bash
curl -N -X POST http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks \
  -H "X-Api-Key: YOUR_API_KEY" \
  -F 'spec={"taskId":"t_1","timeoutMs":30000};type=application/json' \
  -F 'input=@task.json;filename=task.json'
```

### DELETE /code/sandboxes/{id}/tasks/{taskId}

Cancels a running task in a code sandbox, or removes the output files of a finished task. A cancelled task's stream ends with an `error` event with code `cancelled`. If the runtime does not confirm the cancel in 5 s, the daemon stops it (see [above](#post-codesandboxesidtasks)).

This route does not wake a stopped sandbox. A stopped sandbox has no running task, so the runner answers `404`. Task `DELETE`s share the [limits of execution `DELETE`s](#http-429--too-many-requests-in-progress).

**Path Parameters:**
- `id` — Code sandbox UUID
- `taskId` — The `taskId` of the task spec

**Response:** `202 Accepted` when the cancel is requested. The response does not wait for the task to stop. `204 No Content` when the task has finished: the daemon removes the task's output files at once. If the daemon is sending the terminal event, the response waits until it is sent. A task that has finished but has not sent its terminal event yet also gets `202`. The daemon then discards its output files, and that event is `done` with no outputs, never `output_limit`. The same applies to a task that finishes while it is being cancelled. Without a `DELETE`, the daemon removes output files after [`CODE_DAEMON_OUTPUT_TTL`](configuration.md#code-daemon).

**Errors:** `400` invalid id, `401` missing or unknown API key, `403` provisioner or scaler key, `404` no code sandbox with this id for the caller, or no task with this id (body `{"code":"not_found","message":"task not running"}`), `429` too many `DELETE`s in progress, `502` no runner for the sandbox, or the daemon refused the headers of its endpoint, `503` runner or daemon not available.

**Example:**

```bash
curl -X DELETE http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks/t_1 \
  -H "X-Api-Key: YOUR_API_KEY"
```

### GET /code/sandboxes/{id}/tasks/{taskId}/outputs/{path}

Gets an output file of a task in a code sandbox. The service sends the request to the code daemon in the sandbox and sends the answer of the daemon back, with no buffering. The daemon answers `200` with the file as `application/octet-stream`, or `404` when the task has no such output file, for example after a [`DELETE`](#delete-codesandboxesidtaskstaskid) or once [`CODE_DAEMON_OUTPUT_TTL`](configuration.md#code-daemon) has passed.

**Path Parameters:**
- `id` — Code sandbox UUID
- `taskId` — The `taskId` of the task spec: 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `_` and `-`
- `path` — The `path` of a file in the `outputs` of the task's `done` event. It can contain `/`. At most 1024 bytes, with no `\`. A path with an empty, `.` or `..` element gets a `307` redirect to the cleaned path, or `400` when the element is percent-encoded

A request counts toward the [in-progress limits](#http-429--too-many-requests-in-progress) and keeps the sandbox active.

**Errors:** `400` invalid id, task id or path, `401` missing or unknown API key, `403` provisioner or scaler key, `404` no code sandbox with this id for the caller, or the sandbox was idle too long, `429` [too many requests in progress](#http-429--too-many-requests-in-progress), `502` no runner for the sandbox, or the daemon answered with a redirect or refused the headers of its endpoint, `503` runner or daemon not available. The daemon sends all other statuses, but never a `3xx`.

**Example:**

```bash
curl -X GET http://localhost:8080/code/sandboxes/SANDBOX_ID/tasks/t_1/outputs/result.json \
  -H "X-Api-Key: YOUR_API_KEY" -o result.json
```

### DELETE /code/sandboxes/{id}

Delete a code sandbox, at once or after a grace period.

**Query Parameters:**
- `gracePeriodSeconds` (optional) — the time that the running tasks get to finish, with the rules of the [delete of a group](#delete-codesandbox-groupsgroup): a whole number from `0` to `1800`. Left out means `0`

With `0`, the service deletes the sandbox before it answers, also when it is draining. This stops all its tasks. When the response of an open task request has started, its event stream stops without a `done` or `error` event. When it has not started, the request gets an error status, for example `503` or `404`.

Above `0`, the service makes the sandbox draining and answers at once. The sandbox then does what a draining sandbox of the [delete of a group](#delete-codesandbox-groupsgroup) does. A sandbox that is already draining keeps its first grace period.

**Response:** `204 No Content` with `0`, when the sandbox is deleted. `202 Accepted` with no body above `0`, when the sandbox is draining. That response does not wait for its tasks.

**Errors:** `400` invalid id or query, `401` missing or unknown API key, `403` provisioner or scaler key, `404` no code sandbox with this id for the caller, `500` the service could not read the sandbox, make it draining or delete it (retry), `502` the runner did not delete the sandbox (the sandbox stays, retry)

**Example:**

```bash
curl -X DELETE "http://localhost:8080/code/sandboxes/SANDBOX_ID?gracePeriodSeconds=300" \
  -H "X-Api-Key: YOUR_API_KEY"
```

### DELETE /code/sandboxes/names/{name}

Delete the code sandboxes of a name in the caller's tenant, at once or after a grace period. With an admin key, the tenant is `__admin__`.

**Query Parameters:**
- `gracePeriodSeconds` (optional) — the time that the running tasks get to finish, with the rules of the [delete of a group](#delete-codesandbox-groupsgroup): a whole number from `0` to `1800`. Left out means `0`

With `0`, the service deletes all code sandboxes of the name before it answers: the current sandbox and the draining sandboxes that no longer hold the name. This stops all their tasks. A sandbox that a create makes while the delete runs can stay.

Above `0`, the service makes the current sandbox of the name draining and answers at once. The sandbox then does what a draining sandbox of the [delete of a group](#delete-codesandbox-groupsgroup) does. A sandbox of the name that is already draining keeps its first grace period.

**Response:** `204 No Content` with `0`, when the sandboxes are deleted. `202 Accepted` with no body above `0`, when the sandboxes of the name are draining. That response does not wait for their tasks.

**Errors:** `400` invalid name or query, `401` missing or unknown API key, `403` provisioner or scaler key, `404` no code sandbox with this name for the caller, `500` the service could not list the sandboxes of the name, make the current one draining or delete one (retry), `502` the runner did not delete one or more sandboxes (the service tries all of them; the ones not deleted stay, retry)

**Example:**

```bash
curl -X DELETE "http://localhost:8080/code/sandboxes/names/scope-1?gracePeriodSeconds=300" \
  -H "X-Api-Key: YOUR_API_KEY"
```

### DELETE /code/sandbox-groups/{group}

Delete all code sandboxes of a group in the caller's tenant, at once or after a grace period. With an admin key, the tenant is `__admin__`. A group with no sandbox is not an error. A sandbox with no group is in no group.

**Path Parameters:**
- `group` — The `group` of the creates. It follows the rule of `name`

**Query Parameters:**
- `gracePeriodSeconds` (optional) — the time that the running tasks get to finish: a whole number from `0` to `1800` (30 minutes), in decimal digits only. Left out means `0`. An empty value, a parameter given two times and any other query parameter return `400`, so a mistake in the query does not delete at once

With `0`, the service deletes the sandboxes before it answers, draining ones too. This stops all their tasks.

Above `0`, the service makes the sandboxes draining and answers at once. A draining sandbox no longer holds its name, so the next create of the name makes a new sandbox. It takes no new task (`410`). Its running tasks finish, and their output files stay until a task `DELETE` or until they expire. Then the service deletes the sandbox. If the grace period ends first, the service deletes the sandbox then, and this stops its tasks. A sandbox that is already draining keeps its first grace period. A delete with `0`, by group, by id or by name, deletes a draining sandbox at once. A draining sandbox counts toward the tenant's `max_sandboxes` quota until it is deleted.

**Response:** `204 No Content` with `0`, when the sandboxes are deleted. `202 Accepted` with no body above `0`, when the sandboxes are draining. That response does not wait for their tasks.

**Errors:** `400` invalid group or query, `401` missing or unknown API key, `403` provisioner or scaler key, `500` the service could not list the sandboxes, make them draining or delete one (retry), `502` the runner did not delete one or more sandboxes (the service tries all of them; the ones not deleted stay, retry)

**Example:**

```bash
curl -X DELETE "http://localhost:8080/code/sandbox-groups/abc:e:42?gracePeriodSeconds=300" \
  -H "X-Api-Key: YOUR_API_KEY"
```

---

## Admin: tenants and API keys

All `/admin/*` routes require an admin API key (`SANDBOX_API_KEYS`) unless marked "Admin or provisioner" or "Admin or scaler". Any other key receives `403`.

### GET /admin/tenants

Admin only. List tenants.

**Response:** `200 OK`

```json
[
  {
    "id": "uuid",
    "name": "string",
    "external_ref": "string",
    "max_sandboxes": 50,
    "created_at": 1700000000
  }
]
```

### POST /admin/tenants

Admin or provisioner. Create a tenant. By default also mints one API key (`create_key` defaults to `true`).

**Request body (optional):**

```json
{
  "name": "my-instance",
  "external_ref": "n8n-instance-id",
  "max_sandboxes": 50,
  "create_key": true
}
```

| Field          | Type   | Required | Default |
|----------------|--------|----------|---------|
| `name`         | string | no       | `""` |
| `external_ref` | string | no       | `""` |
| `max_sandboxes`| int    | no       | `SANDBOX_API_DEFAULT_MAX_SANDBOXES` (`50`) |
| `create_key`   | bool   | no       | `true` |

`name` is an optional human-readable label. `external_ref` is an optional opaque id from the caller (for example an n8n instance id); the API does not enforce uniqueness. Unknown fields return `400`.

`max_sandboxes` is the per-tenant sandbox quota (`0` = unlimited). Must be between `0` and `2147483647`. When omitted, the service default applies. With a provisioner key an explicit value must be between `1` and `SANDBOX_API_DEFAULT_MAX_SANDBOXES`; `0` and larger values return `400`.

**Response:** `201 Created`

```json
{
  "tenant": {
    "id": "uuid",
    "name": "my-instance",
    "external_ref": "n8n-instance-id",
    "max_sandboxes": 50,
    "created_at": 1700000000
  },
  "key": {
    "id": "uuid",
    "tenant_id": "uuid",
    "prefix": "a1b2c3d4",
    "created_at": 1700000000,
    "api_key": "sbk_a1b2c3d4_…"
  }
}
```

The plaintext `api_key` is only returned on create. Store it securely.

**Errors:** `400` invalid body, unknown field or `max_sandboxes` out of bounds, `403` tenant or scaler key

**Example:**

```bash
curl -X POST http://localhost:8080/admin/tenants \
  -H "X-Api-Key: ADMIN_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"cloud-instance-1","external_ref":"inst_123"}'
```

### GET /admin/tenants/{id}

Admin only. Get a tenant by id. Returns the tenant object, as in [PATCH](#patch-admintenantsid).

**Errors:** `400` invalid tenant id, `404` tenant not found

### PATCH /admin/tenants/{id}

Admin or provisioner. Change a tenant's limits. A provisioner key may change any tenant, not only the ones it created.

**Request body:**

```json
{
  "max_sandboxes": 20
}
```

`max_sandboxes` is required and has the same bounds as on [create](#post-admintenants): `0`…`2147483647` with an admin key, `1`…`SANDBOX_API_DEFAULT_MAX_SANDBOXES` with a provisioner key. Unknown fields return `400`.

The tenant's sandboxes are never touched. If the new limit is below the tenant's current count, creating a new sandbox returns `403` until the tenant is below it again.

**Response:** `200 OK` with the updated tenant, as `GET /admin/tenants/{id}` returns it.

```json
{
  "id": "uuid",
  "name": "my-instance",
  "external_ref": "n8n-instance-id",
  "max_sandboxes": 20,
  "created_at": 1700000000
}
```

**Errors:** `400` invalid tenant id, invalid body, or `max_sandboxes` missing or out of bounds, `403` tenant key, `404` tenant not found

**Example:**

```bash
curl -X PATCH http://localhost:8080/admin/tenants/0f0e0d0c-0000-4000-8000-000000000001 \
  -H "X-Api-Key: PROVISIONER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"max_sandboxes":20}'
```

### DELETE /admin/tenants/{id}

Admin or provisioner. Delete a tenant and its API keys (`204`, also when the tenant does not exist).

Fails with `409 Conflict` if the tenant still owns sandboxes — delete those first with an admin key or the tenant's own key; a provisioner key cannot. This avoids orphaning running sandboxes after credentials are removed.

**Errors:** `400` invalid tenant id, `409` tenant owns sandboxes

`DeleteTenant` locks the tenant row while checking ownership and deleting, and tenant sandbox `Create` takes the same lock before insert. That closes the race where a sandbox create is in flight (runner VM already started, store row not yet written) while delete sees an empty count.

### GET /admin/tenants/{id}/keys

Admin only. List API key metadata for a tenant (no plaintext secrets), newest first. Returns an array of `{id, tenant_id, prefix, created_at, revoked_at}`. A revoked key stays in the list; `revoked_at` is its revocation time in Unix seconds and is left out for an active key.

**Errors:** `400` invalid tenant id, `404` tenant not found

### POST /admin/tenants/{id}/keys

Admin only. Mint an additional API key for the tenant. Returns `{id, tenant_id, prefix, created_at, api_key}` with the plaintext `api_key` once (`201`).

**Errors:** `400` invalid tenant id, `404` tenant not found

### DELETE /admin/tenants/{id}/keys/{keyId}

Admin only. Revoke an API key (`204`). The API replica that handles the revoke rejects the key from the next request on; other replicas may still accept it for up to `SANDBOX_API_KEY_CACHE_TTL` (default `15s`). Exec streams that are already open keep running.

**Errors:** `400` invalid id, `404` api key not found (also when the key belongs to another tenant)

---

## Shared volumes

A shared volume is a tar of content published for all tenants. It is addressed by the sha256 of its tar, as `sha256:<64 lowercase hex digits>`, and may carry a name. Tenant and admin keys attach it with `volumes` on [`POST /sandboxes`](#post-sandboxes). These routes take admin and volume publisher keys only; tenant, provisioner and scaler keys get `403`. Without a volume store (`SANDBOX_API_VOLUME_STORE` empty) admin and volume publisher keys get `501` with reason `volume_store_disabled`. Limits are in [limits.md](limits.md#shared-volumes).

A shared volume as these routes return it:

```json
{
  "digest": "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
  "name": "n8n-assistant-2.45.5",
  "bytes": 104857600,
  "tar": {"entries": 41234, "content_bytes": 391000000, "decompressed_bytes": 412000000},
  "image": {"bytes": 1073741824, "digest": "sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
  "published_at": 1763380000
}
```

- `bytes` is the tar as published. `tar.entries` counts the entries, plus each parent directory the tar does not list. `tar.content_bytes` is the total size of its regular files. `tar.decompressed_bytes` is its length after decompression.
- `image` is the ext4 image a runner built of the tar. It is left out when the volume has none: without `SANDBOX_API_VOLUME_BUILD=firecracker`, or when the volume was published before it was set.
- `name` is left out when the volume has none.
- `published_at` is the Unix time in seconds it became ready.

No route returns the content.

### PUT /shared-volumes/sha256:{hex}

Publishes the request body, a tar or a gzip-compressed tar, with `Content-Length` (no chunked upload). The optional query parameter `name` names the volume: 1 to 128 bytes of `a-z`, `0-9`, `.`, `_` and `-`, starting and ending with a letter or digit.

The API checks the tar while it arrives, and stores it only if all of these hold:

- It holds only directories, regular files and symbolic links, with relative paths without `..`.
- No entry goes through a symbolic link of the tar.
- It has at least one entry and is within the limits.
- It has the sha256 in the URL.

The API answers before it reads the body when it can: `200` for a digest that is published, `409`, `411`, `413` for a `Content-Length` over the limit, `422` for a `Content-Length` of 0 and `429` when this API instance has no free publish slot. A client that sends `Expect: 100-continue` then uploads nothing. The API checks the other limits while the tar arrives. An upload may take as long as it keeps sending: it fails with `408` after a minute without a byte, or after an hour. Once the body has arrived, the publish finishes even if the client goes away.

With `SANDBOX_API_VOLUME_BUILD=firecracker`, a runner builds the volume's ext4 image in the same request. A busy runner passes the build on; a failed build is not retried.

A name never moves to another digest. To publish other content under a name, `DELETE` the volume that has it, then publish.

**Response:** `201 Created` with the volume and `Location: /shared-volumes/sha256:{hex}`. `200 OK` with the volume when this digest is already published: its body is not read, and the volume gets the name if it has none.

**Errors:**

| Status | `reason` | When |
| --- | --- | --- |
| `400` | | Malformed digest, name or query string, `name` given twice, another query parameter, or the body broke off |
| `403` | | Not an admin or volume publisher key |
| `408` | | The upload stalled for a minute or took more than an hour |
| `409` | `name_taken` | Another volume, ready or being published, has the name |
| `409` | `name_mismatch` | This digest is published under another name |
| `409` | `publish_in_progress` | This digest is being published by another request. `Retry-After: 30` |
| `409` | `shared_volume_limit` | The service holds its maximum number of shared volumes |
| `411` | | No `Content-Length` |
| `413` | `too_large` | The tar, its counts or its image are over a [limit](limits.md#shared-volumes) |
| `422` | `invalid_tar` | The tar breaks a rule above, can't be read, or has no entries |
| `422` | `digest_mismatch` | The body does not have the sha256 in the URL |
| `422` | `build_failed` | The image build failed because of the tar (`tar`, `too_large`, `no_space`) |
| `429` | `publish_limit` | Two publishes are already in progress on this API instance. `Retry-After: 30` |
| `501` | `volume_store_disabled` | No volume store |
| `502` | `build_failed` | The image build failed on the runner. The message names the reason |
| `503` | `no_capacity` | No runner took the image build within 5 minutes. `Retry-After: 30` |
| `503` | `publish_interrupted` | The API instance is shutting down, or the publish lost its lease. Publish again: the retry answers `200` if the volume got published after all |

A failed publish removes what it stored. If that removal fails, the API logs a warning, and a later sweep removes it. A volume that became ready although its publish failed, as when the database's answer was lost, stays published: a retry answers `200`.

**Example:**

```bash
curl -T bundle.tar -H "X-Api-Key: VOLUME_PUBLISHER_KEY" \
  "http://sandbox-api:8080/shared-volumes/sha256:$(sha256sum bundle.tar | cut -d' ' -f1)?name=n8n-assistant-2.45.5"
```

### GET /shared-volumes/sha256:{hex}

Returns the volume (`200`), `404` if no volume with that digest is ready. `HEAD` answers the same without a body.

### GET /shared-volumes

Returns every ready volume as an array, newest first, without paging. `?name={name}` returns the one with that name, or `[]`.

### DELETE /shared-volumes/sha256:{hex}

Deletes the volume (`204`). It is hidden and its name is free at once. Sandboxes that have it keep it. A sweep removes its stored objects no sooner than 20 minutes later, so that a sandbox create that found it before the delete can still download it. `404` if no volume with that digest is ready, `409` `publish_in_progress` while it is being published.

---

## Admin: runners

### GET /admin/runners

Admin or scaler. Lists every registered runner, ordered by `id`, with the capacity it last reported. Runners that stopped heartbeating stay in the list: the in-memory registry drops a runner when it disconnects, the Postgres registry never does. Filter on `healthy` and `last_seen` to keep the live ones. Runner addresses are not returned.

`cordoned` is `true` while the runner is [cordoned](#put-adminrunnersidcordon--delete-adminrunnersidcordon). `cordoned_by` names the cordon's owner, `admin` or `scaler`, and `cordoned_at` is the Unix time in seconds when the API recorded that owner. They are `""` and `0` when the runner isn't cordoned or the owner is unknown, such as for a cordon set on the runner directly.

**Response:** `200 OK`

```json
{
  "runners": [
    {
      "id": "runner-1",
      "healthy": true,
      "cordoned": true,
      "cordoned_by": "scaler",
      "cordoned_at": 1699999900,
      "capacity_total": 20,
      "capacity_used": 7,
      "capacity_stopped": 2,
      "last_seen": 1700000000
    }
  ]
}
```

`last_seen` is the Unix time in seconds of the runner's last heartbeat. `runners` is `[]` when none are registered.

**Errors:** `403` provisioner or tenant key, `500` registry read failed

**Example:**

```bash
curl http://localhost:8080/admin/runners -H "X-Api-Key: SCALER_KEY"
```

### PUT /admin/runners/{id}/cordon · DELETE /admin/runners/{id}/cordon

Admin or scaler. `PUT` cordons the runner: it gets no new sandboxes and keeps serving its running ones. A request that would wake one of its sandboxes whose `status` is `stopped` deletes the sandbox and gets `404 sandbox not found` instead, so the client creates it again on another runner. If the runner can't be reached, the API removes only its own record and still answers `404`; a runner that is in fact still up keeps the sandbox until it restarts. A runner that has sent no heartbeat within `SANDBOX_API_RUNNER_HEARTBEAT_GRACE` gets 5 s to answer. The in-memory registry forgets a runner's cordon and its owner when the runner disconnects. If the runner answers but the delete fails, the request gets `503` and the sandbox stays, so a retry tries again. A stopped sandbox that gets no such request stays until the idle sweeper deletes it or the runner is reimaged or removed. `DELETE` uncordons the runner, which restores wakes. Both are idempotent. A runner restart clears the cordon.

The key's role owns the cordon (`cordoned_by` in `GET /admin/runners`). An admin key may cordon and uncordon any runner, and its `PUT` takes the cordon over. A scaler key may cordon a runner that isn't cordoned, and change only the cordons it owns: on any other cordon, including one whose owner is unknown, it gets `409 runner cordoned by someone else` and the runner isn't asked. A scaler key's `DELETE` never undoes an admin's cordon: if an admin key takes the cordon over after the `DELETE` checked the owner, the API cordons the runner again and the `DELETE` gets that `409`. A repeated `PUT` by the owner keeps `cordoned_at`. `DELETE` clears the owner. The API records the owner before it asks the runner, and the runner's heartbeats clear it once they report no cordon, but not within 30 s of `cordoned_at`. So after a failed `PUT` or a runner restart, the owner can still refuse scaler keys for up to 30 s. A failed admin `PUT` on a runner that is already cordoned leaves the admin as its owner.

**Response:** `200 OK`

```json
{"id": "runner-1", "cordoned": true, "cordoned_by": "scaler"}
```

**Errors:** `403` provisioner or tenant key, `404` unknown runner, `409` another runner now has its address, or a scaler key and someone else's cordon, `500` the owner could not be recorded, `502` the runner did not apply it, `503` the runner is unreachable or has stopped heartbeating

**Example:**

```bash
curl -X PUT http://localhost:8080/admin/runners/runner-1/cordon -H "X-Api-Key: SCALER_KEY"
```

---

## Admin: capacity scaler

### GET /admin/scaler

Admin only. Forwards to `SANDBOX_API_SCALER_URL`'s `/policy` endpoint; on success, relays the response body unchanged and copies `Content-Type` when present. The scaler itself is operated privately, outside this repository.

The scaler authenticates its own callers, so send its bearer token in the `Authorization` header; the API forwards that header as is. The admin key in `X-Api-Key` is not forwarded.

- `SANDBOX_API_SCALER_URL` unset → `503 {"error": "scaler not configured", "code": 503}`.
- Set but the scaler is down, times out (5s), redirects, answers anything other than `200` (including `401` for a missing or wrong token), or returns a body over 1 MiB → `503 {"error": "scaler unavailable", "code": 503}`.
- Set and reachable → `200` with the scaler's response body, unchanged.
