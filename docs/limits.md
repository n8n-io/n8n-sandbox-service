# Limits

Every limit a client or operator can run into, with its default. The variables are described in [configuration.md](configuration.md), the status codes in [API.md](API.md).

## Requests in progress

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Requests in progress per tenant, on each API replica | 512 | `SANDBOX_API_MAX_INFLIGHT_PER_TENANT` | `429` `tenant_request_limit`, `Retry-After: 1` |
| Execution `DELETE`s in progress per tenant, on each API replica | 16 | fixed | the same |
| Requests in progress per sandbox, from all replicas | 256 | `SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX` | `429` `sandbox_request_limit`, `Retry-After: 1` |
| Execution `DELETE`s in progress per sandbox | 4 | fixed | the same |

Creates, exec, file and code sandbox task requests count; a stream counts until it ends, a create until the runner has finished it. `GET /sandboxes`, `GET` and `DELETE /sandboxes/{id}`, code sandbox deletes, admin routes and admin keys are not counted. Setting a limit to `0` turns it and its `DELETE` reserve off. Nothing caps all tenants together on a replica.

## Request rate

There is no rate limit, and failed authentication is not throttled. Each request with a tenant key costs a database lookup, a wrong key too.

## Sandboxes

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Sandboxes per tenant | 50 | the tenant's `max_sandboxes`: `SANDBOX_API_DEFAULT_MAX_SANDBOXES` when created; admin keys may set any value, `0` = unlimited; provisioner keys 1 to the default | `403` `tenant sandbox quota exceeded`. Lowering it keeps existing sandboxes |
| Sandboxes per runner | Docker 1000; Firecracker derived from host memory ([slots](configuration.md#firecracker-slots)) | `SANDBOX_RUNNER_CAPACITY_TOTAL` | the API tries up to 3 runners within 5 s, then `503` `no_capacity`, `Retry-After: 1` |
| Free space on a Firecracker runner's data volume | 5%, plus the volume cache's unused budget when the cache is on that volume | fixed; `SANDBOX_RUNNER_VOLUME_CACHE_MAX_BYTES` | creates and volume builds are refused like a full runner |

Sandboxes created with an admin key count against no quota. The API knows a runner's usage from its last heartbeat (every 10 s), so a burst of creates can overshoot a Docker runner, which counts stopped sandboxes too and never refuses. A Firecracker runner refuses past its slots, and the API tries another. On Firecracker a stopped sandbox gives up its slot, so waking it needs a free one, otherwise `503` with no `Retry-After`; a stop with no room for its memory snapshot fails and the sandbox keeps running ([data volume](../internal/runner/runtime/firecracker.ee/README.md#data-volume)).

## Sandbox lifetime

A sandbox has no maximum lifetime; it lives as long as it is used.

| Limit | Default | Set by |
| --- | --- | --- |
| Idle time before a sandbox is stopped, or deleted if `ephemeral` | 1 h | `SANDBOX_API_IDLE_STOP_AFTER` |
| Idle time before a stopped sandbox is deleted; requests get `404` from then on | 24 h | `SANDBOX_API_IDLE_DELETE_AFTER` |
| Extra wait before a general sandbox delete | 1 min | `SANDBOX_API_IDLE_DELETE_SAFETY_BUFFER` |
| How often the sweeper checks general sandboxes | 1 min | `SANDBOX_API_IDLE_SWEEP_INTERVAL` |
| Extra wait before a code sandbox delete | 15 s | `SANDBOX_API_CODE_IDLE_DELETE_SAFETY_BUFFER` |
| How often the sweeper checks code sandboxes | 15 s | `SANDBOX_API_CODE_IDLE_SWEEP_INTERVAL` |
| How often the API checks the drain deadlines of code sandboxes | 1 min | fixed |

Exec, file, task and output download requests count as use; `GET /sandboxes/{id}` does not. Code sandboxes have their own [idle windows and sweep timing](architecture.md#sandbox-activity).

## Executions

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Run time of a command | 5 min | `timeout_ms` | the command is killed; the `exit` event has `timed_out: true` |
| Largest `timeout_ms` | 15 min | `SANDBOX_RUNNER_MAX_EXEC_TIMEOUT`, `0` = no limit | `400` |
| Commands per sandbox | no limit | | a command outlives its stream, so the requests in progress do not cap them; until they exit or time out they share the sandbox's processes and memory, which also holds their kept output |
| Output kept per execution | 16 MiB | `SANDBOX_EXEC_MAX_EVENT_BYTES` | the oldest events are dropped; asking for them gets `410`, and a stream that falls that far behind ends without `exit` |
| How long a finished execution is kept | 10 min, checked every minute | `SANDBOX_EXEC_RETAIN` | `GET` answers `404`; a `POST` with the same `exec_id` runs the command again |
| Cancelling with `DELETE` | 10 s | fixed | `503` |

Output arrives in pieces of at most 64 KiB; there is no limit on total output.

## Code sandbox tasks

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| Run time of a task | required, no default | `spec.timeoutMs` | the task is cancelled; the stream ends with `error` code `timeout` |
| Largest run time | 1 min, at most 15 min | `CODE_DAEMON_MAX_TASK_TIMEOUT` | a larger `spec.timeoutMs` is lowered to it |
| Stopping a task after a timeout, a cancel or a closed stream | 5 s | fixed | the runtime is stopped at once, and its other tasks end with `error` code `crashed`. Later tasks in the sandbox fail |
| Cancelling with `DELETE` | 10 s | fixed | `503` |

## Sizes

| Limit | Default | Set by | When reached |
| --- | --- | --- | --- |
| File upload, per request | 10 MiB | `SANDBOX_API_MAX_FILE_BYTES` and `SANDBOX_RUNNER_MAX_FILE_BYTES`; the lower wins | `400` `request body too large`. Appending can grow a file past it |
| Code sandbox task request | 64 MiB of input files, plus 1 MiB for the `spec` and the multipart headers | `SANDBOX_API_MAX_TASK_INPUT_BYTES`, `SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES` and `CODE_DAEMON_MAX_INPUT_BYTES`; the lowest wins | `400` `request body too large` |
| Code sandbox memory | the `memoryMb` of the create, at most 1024 MB | `SANDBOX_API_CODE_MAX_MEMORY_MB` sets the maximum. Keep it at or below `SANDBOX_RUNNER_CODE_MAX_MEMORY_MB`. The minimum, 64 MB, is fixed | `400` on create. `502` when over the maximum of the runner only |
| Code sandbox lanes | one lane. The `maxConcurrency` of the create, at most 32, is checked but not applied yet | `SANDBOX_API_CODE_MAX_CONCURRENCY` | `400` on create |
| Code sandbox idle timeout | `idleTimeoutMs` (at most 1 h by default), rounded up to seconds for cleanup. If unset or `0`, use `SANDBOX_API_IDLE_STOP_AFTER`, then `SANDBOX_API_IDLE_DELETE_AFTER` if stop is off. Both off means no fallback | `SANDBOX_API_CODE_MAX_IDLE_TIMEOUT` | `400` on create |
| Code sandbox CPU | one core | `SANDBOX_RUNNER_CODE_CPU_PERCENT` | the sandbox is throttled |
| File download | no limit | | |
| File listing, copy, move | no limit | | |
| `GET /sandboxes` | no paging | | |
| Body of a create | 16 KiB | fixed | `400` |
| Body of a code sandbox create | 4 KiB | fixed | `400` |
| Grace period of a code sandbox delete | 30 min | fixed | `400` |
| Body of a tenant create or update | 4 KiB | fixed | `400` |
| Body of an exec, copy or move | 1 MiB | fixed | `400` |

## Sandbox volumes

All fixed. [API.md](API.md#post-sandboxes) has the `volumes` field.

| Limit | Value | When reached |
| --- | --- | --- |
| Volumes per sandbox, those left out included | 8 | `400` |
| Mount path | absolute and clean, below `/mnt/`, at most 255 bytes; none the same as or below another of the sandbox | `400` |
| Size of a sandbox's volumes on its runner: images by their size, tars by their size plus the room for their unpacked files | 10 GiB | a required volume: `422` `volume_too_large`; an optional one that doesn't fit after the required ones and the optional ones before it is left out (`too_large`) |
| Download link a runner gets for a volume | valid 10 min | |

## Shared volumes

All fixed. [API.md](API.md#shared-volumes) has the routes.

| Limit | Value | When reached |
| --- | --- | --- |
| Tar as published, plain or gzip | 4 GiB | `413` `too_large`, before the body is read |
| Entries of the tar, plus the parent directories it does not list | 1,000,000 | `413` `too_large` |
| File content in the tar | 4 GiB | `413` `too_large` |
| Tar once decompressed, headers and padding included | 8 GiB | `413` `too_large` |
| Image, with `SANDBOX_API_VOLUME_BUILD=firecracker` | 5 GiB | `413` `too_large` |
| Volume on a runner: its image, or its tar plus its unpacked files | 10 GiB | `413` `too_large` |
| Wait for a runner to build the image | 5 min | `503` `no_capacity`, `Retry-After: 30` |
| One image build | 30 min | `502` `build_failed` (`timeout`) |
| Path or link target of an entry | 4,095 bytes | `422` `invalid_tar` |
| Name | 1–128 bytes of `a-z`, `0-9`, `.`, `_`, `-`; starts and ends with a letter or digit | `400` |
| Names per volume, and volumes per name | 1 | `409` `name_mismatch` or `name_taken` |
| Shared volumes, ready or being published | 1,000 | `409` `shared_volume_limit` |
| Publishes in progress, per API replica | 2 | `429` `publish_limit`, `Retry-After: 30` |
| A publish of a digest another request is publishing | | `409` `publish_in_progress`, `Retry-After: 30` |
| `GET /shared-volumes` | no paging | |

The tar and image limits keep a runner's download within `SANDBOX_RUNNER_VOLUME_FETCH_TIMEOUT`. With a builder, the image limit is reached before the entry limit, at about 580,000 entries. The entry limit bounds the memory the [volume builder](../internal/runner/runtime/firecracker.ee/README.md#volume-builder) spends on the entries. Publishes count against no tenant's requests in progress.

## Time limits on requests

| What | Limit |
| --- | --- |
| Sending the request headers (API, runner and sandbox daemon; code daemon: 5 s) | 10 s |
| Sending the whole request, so also an upload | 30 s; a shared volume publish instead: 1 min without a byte, 1 h in all |
| An idle keep-alive connection | 120 s; code daemon: 1 min |
| A response, including a stream | no limit; 30 s on the API's dedicated metrics listener |
| Creating a sandbox | 3 min on the runner; the API waits up to 4 min and finishes the create even if the client has gone |
| Stopping, waking or deleting a sandbox on the runner | 2 min; the sweeper waits up to 3 min |
| A started or woken sandbox's daemon to answer | 60 s |
| `PUT`/`DELETE /admin/runners/{id}/cordon`, `GET /admin/scaler` | 10 s, 5 s |
| The database call that makes code sandboxes draining | 10 s, then `500` |

The API sets no deadline on its other request-path database calls or on a runner's response headers, so a database or runner that hangs holds requests until their clients give up.

Each API replica uses at most 25 database connections, 1 with SQLite, and a request waits for a free one. With Postgres it opens up to `SANDBOX_API_IDLE_SWEEP_CONCURRENCY + 7` more (15 by default) for sandbox locks. A create that names an `id`, a `DELETE /sandboxes/{id}` and a code sandbox delete each hold one until they finish (a delete by name or by group holds one for each sandbox in turn), the drain timeout sweep holds one while it deletes a sandbox, the code drainer holds up to 2 while it deletes drained sandboxes, and the two idle sweepers together hold up to `SANDBOX_API_IDLE_SWEEP_CONCURRENCY`, leaving 4 for requests on the sweeping replica; further ones wait. Size Postgres `max_connections` for both pools on every replica.

## Resources per sandbox

| Resource | Docker (Sysbox) | Firecracker |
| --- | --- | --- |
| Memory | 512 MB, `SANDBOX_RUNNER_DEFAULT_MEMORY_MB` | 512 MiB, fixed when the golden snapshot is built |
| CPU | 1 core, `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT` | 1 vCPU, fixed when the golden snapshot is built |
| Processes | 256, `SANDBOX_RUNNER_DEFAULT_PIDS_MAX` | no limit set |
| Disk | no quota, unless `SANDBOX_RUNNER_DEFAULT_DISK_QUOTA_MB` and a [quota pool](configuration.md#disk-quotas) | 2 GiB root filesystem, fixed when the template is built |
| Network | `public` or `none` egress, plus [`bifrost`](security-model.md#bifrost-egress) on Docker only. Chosen at create. No bandwidth limit. | `public` or `none` egress, chosen at create. No bandwidth limit. |

On Docker, memory, CPU and process limits apply only with `SANDBOX_RUNNER_ENABLE_CGROUPS=true` (the default).

## Retries

`429` and `503` `no_capacity` carry `Retry-After: 1`, or `30` on a [shared volume](#shared-volumes) publish; a code sandbox create `503` that tells to retry (runner not ready, name changed during create, volume store unavailable) carries `1`; other `503`s carry none. The [SDK](../sdk/README.md) ignores `Retry-After`, except on a shared volume publish, where it waits that long (at most 60 s). It retries `429`; `503` and network errors only for idempotent requests; and a create on `503` `no_capacity`, or on any `503` when it names an `id`. It retries up to 3 times after 200 ms, doubling up to 10 s, with jitter, and resumes a broken exec stream up to 10 times per command, 250 ms apart.
