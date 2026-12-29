# Observability

The service answers "why was this request slow?" with two things: a trace id
that runs through every log event a request touches, and events wide enough that
one line explains one operation. Metrics stay for aggregates and alerting.

## Trace context

The API establishes a [W3C trace context](https://www.w3.org/TR/trace-context/)
for every request in its outermost middleware, then forwards it to the runner:

| Hop | Carrier |
| --- | --- |
| Client → API | `traceparent` HTTP header (optional, see [API.md](API.md#request-tracing)) |
| API → runner (exec, files) | `traceparent` HTTP header on the proxied request |
| API → runner (create, stop, delete) | `traceparent` gRPC metadata |
| Runner → sandbox lifecycle | Go context, down to the create and wake events |

Rules:

- An inbound `traceparent` is adopted only if it is a valid W3C value, and only
  its trace id, parent id, and flags are kept; anything else is replaced with a
  freshly generated one. What the API logs and forwards to the runner is always
  rebuilt from those parsed fields, so a caller cannot inject content into the
  service's logs or make it relay bytes of their choosing.
- `tracestate` is never read or logged. The HTTP hops forward it unchanged, like
  any other header; the gRPC hop does not carry it.
- Every event carries `trace_id`, the 32 hex character trace-id field of the
  traceparent. That is the join key across processes.
- A wake started by one request may be shared by others that arrive while it
  runs, so the wake event carries the trace id of the request that started it.

## Events

These log messages are canonical events: one line that explains one operation,
and what the queries below select on.

| Event | Emitter | Emitted when |
| --- | --- | --- |
| `request` | API | A request finishes, including one rejected by middleware |
| `request` | Runner | A request proxied from the API (exec, files) finishes |
| `firecracker sandbox created` | Runner | A sandbox is created and its guest daemon answers |
| `firecracker sandbox woke` | Runner | A stopped sandbox is restored and its guest daemon answers |
| `firecracker guest died` | Runner | A microVM exited without the runner stopping it |
| `docker guest died` | Runner | A sandbox container exited without the runner stopping it |
| `docker sandbox recovered` | Runner | A restarted container's network policy was reapplied and its daemon answered |

The runner's `request` event only records `trace_id`, `method`, `path`, and
`duration_ms`; the API's is the wide one, and the runner's lifecycle events hold
the detail of what happened underneath. Health and metrics routes are logged on
neither binary.

Diagnostics are the other lines the two binaries log. They are not part of this
contract — no guarantee of one per operation, and their fields change with the
code that emits them — but a diagnostic logged with a request's context also
carries that request's `trace_id`, so the step a failed create died on comes
back alongside its canonical event. The create path does this for runner
selection, the gRPC create, and the store write.

To get it in new code, log through `slog`'s context-taking functions
(`InfoContext`, `ErrorContext`, and so on): the handler both binaries install
adds the trace id whenever the context has one. Background work such as the
idle sweeper has no request context and so no trace id.

### API: one event per request

The API emits exactly one `request` event per request, whatever the outcome:

| Field | Notes |
| --- | --- |
| `trace_id` | Join key for every other event of this request |
| `method`, `path`, `query`, `status`, `duration_ms` | Always present |
| `tenant_id` | Present for tenant-authenticated requests |
| `sandbox_id`, `runner_id` | Present on create and on proxied sandbox routes |
| `sandbox_ids` | Present on a code sandbox delete by name or by group: the sandboxes that the request deleted or made draining |
| `ttfb_ms` | Proxied routes: time until the runner's response headers arrived. For a streamed exec this is time to first byte, not the full response |

### Runner: one event per sandbox lifecycle operation

The Firecracker runner emits `firecracker sandbox created` and
`firecracker sandbox woke` with the full step breakdown:

| Field | Notes |
| --- | --- |
| `trace_id` | Matches the API event for the request that caused the operation |
| `sandbox_id`, `vm_id`, `slot` | Identity of the sandbox and the slot it occupies |
| `op` | `create`, `ensure_running` or `recover`, matching the metric labels |
| `recovered` | On a wake: whether it was a crash recovery rather than an ordinary wake |
| `total_ms` | Whole operation |
| `<step>_ms` | One field per step below |

Steps, in order:

| Step | Operation | What it covers |
| --- | --- | --- |
| `acquire_volumes` | create, with volumes | Get every volume image from the runner's cache, waiting for downloads |
| `clone_rootfs` | create | Copy the template rootfs for the new sandbox |
| `clone_snapshot` | create | Copy the golden memory and state snapshot |
| `prepare_jail` | create, wake, recover | Jailer directory and device setup |
| `setup_network` | create, wake, recover | Network namespace, tap device, and rules |
| `start_jailer` | create, wake, recover | Launch the jailer and Firecracker process |
| `wait_socket` | create, wake, recover | Wait for the Firecracker API socket |
| `load_snapshot` | create, wake | Restore the VM from the snapshot |
| `patch_volumes` | create, with volumes | Tell the guest each volume drive's size |
| `cold_boot` | recover | Boot the sandbox's own rootfs, replacing the restore |
| `start_proxy` | create, wake, recover | Start the host-side daemon proxy |
| `probe_daemon` | create, wake, recover | First successful call to the in-guest daemon |
| `mount_volumes` | create, recover | Volume mount request, after which the guest daemon drops root |

A wake skips the two clone steps, since the sandbox's disk already exists, and
`mount_volumes`. A recovery skips the clone steps too and swaps `load_snapshot`
for `cold_boot` — the field to compare when reading recovery latency against an
ordinary wake. `acquire_volumes` and `patch_volumes` appear only for sandboxes
with volumes. In `sandbox_lifecycle_step_duration_seconds`, an
`acquire_volumes` that waited for a download longer than 5 s lands above the
top bucket; the event has its time, and
`sandbox_volume_cache_download_duration_seconds` (buckets up to 600 s) the
download's.

### Runner: volumes

The attach and left-out events name `sandbox_id`, the volume's `drive`
(Firecracker) or `index` (Docker) and `sha256`; the unpack events name the
object's `scope` and `sha256`. None names the read URL or a path from inside
a tar.

| Event | Level | Notes |
| --- | --- | --- |
| `firecracker volume attached`, `docker volume attached` | info | At the end of a create that succeeded, per volume the sandbox has |
| `firecracker volume left out`, `docker volume left out` | warn | At the end of a create that succeeded, per optional volume it left out; `reason` as in the echo, and for one left out by the cache its `err` |
| `firecracker volume not mounted after cold boot` | warn | A cold boot's guest did not mount an optional volume the create had mounted; `reason` |
| `volume cache unpack finished`, `volume cache unpack failed` | info, warn | Per `tar` the cache unpacked, after its download: `scope`, `sha256`, `duration_ms`, and the tree's `inodes` and `allocated_bytes`, or the `result` and `err` |

### Runner: guest deaths

`firecracker guest died` is emitted once when a microVM's process exits without
the runner having killed it — a guest kernel panic, a host `SIGKILL` of the VMM,
or a reboot from inside the guest. It has no `trace_id`: nothing requested it.

| Field | Notes |
| --- | --- |
| `sandbox_id`, `vm_id`, `slot` | Identity of the sandbox and the slot it was on |
| `err` | The wait error of the exited process, or null on a clean exit |

The recovery that follows on the next request is the `firecracker sandbox woke`
event with `op=recover` (behavior in
[architecture.md](architecture.md#recovering-a-crashed-guest)).

On the Docker runner, `docker guest died` (`sandbox_id`, `container_id`) comes
from the runner's `docker events` stream, so a `docker event stream ended,
reconnecting` warning is worth alerting on: while it is down, crashes go
unreported and restarted sandboxes are served without their `409`. Neither gauge
moves for a Docker crash — the container never leaves — so the death counter is
the only signal. The repair is `docker sandbox recovered`, emitted once the
restarted container's network policy has been reapplied.

## Metrics

The step timings also go to `sandbox_lifecycle_step_duration_seconds{operation,step}`
on the runner, for percentiles across the fleet. Use the events to take apart a
single slow operation, the histogram to see whether it is representative.

Related series:

- `sandbox_guest_deaths_total` — one increment per guest death event on either
  backend, for alerting on a crash rate the events alone would not surface.
- `sandbox_recoveries_total{result}` — recovery attempts, one per crash rather
  than one per request the crash stranded. Read against the death counter: deaths
  without recoveries are crashed sandboxes nobody came back to, and
  `result="error"` is one the runner could not bring back, including a sandbox
  refused for want of capacity before any boot was attempted. `result` carries
  `success` or `error`, the same pair as every other `result` label here.
- `sandbox_volume_mount_requests_total{result}` — the guest volume mount request
  of each Firecracker create and cold boot, once per request. `result` is
  `success` when every drive mounted. A request where some did not counts
  under the reason of the first in request order: `drive` (a drive could not
  be read or flushed, or never showed its expected size), `mount_point` or
  `mount`; whether that fails the create depends on the volume. A request
  that failed as a whole fails the create or wake: `no_response`,
  `invalid_request`, `invalid_answer` (an answer that doesn't fit the
  request), `already_mounted`, `unsupported` (the daemon has no endpoint or no
  root; a failure only when volumes were named), or `error`.
- `sandbox_volumes_left_out_total{reason}` — optional volumes a create that
  succeeded left out: `cache_full`, `timeout`, `download`, `unpack` (a `tar`
  that breaks the volume tar rules or holds more than its counts, Docker),
  or the guest's `drive`, `mount_point` or `mount` (Firecracker).
- `sandbox_volume_cache_unpacks_total{result}` — `tar` objects the volume
  cache unpacked after their download: `success`, `invalid` (the tar breaks
  the volume tar rules or holds more than its counts), `full` (the disk filled
  up), `timeout` (the fetch timeout ended the unpack or its wait for one of
  the two unpack slots), `io`. A failed unpack fails the fetch and leaves
  nothing on disk. `sandbox_volume_cache_unpack_duration_seconds` times the
  unpacks that succeeded.
- `sandbox_volume_builds_total{result}` — volume image builds asked of a
  Firecracker runner. `result` is `success`; a failed build's reason: `tar`,
  `too_large` or `no_space` (the tar's fault), `format`, `mount`, `fsck` or
  `internal` (the runner's or its builder's), `timeout`; or why none ran:
  `busy` (the runner's one build was running), `refused` (cordoned, not ready
  or short of disk), `invalid_request`, `canceled`.
  `sandbox_volume_build_duration_seconds` times the builds the runner
  accepted, from the tar's first byte to the end of the call. Each build logs
  `firecracker volume build finished` or `firecracker volume build failed`
  with its sizes and step timings.
- `sandbox_shared_volume_publishes_total{result}` — shared volume publishes on
  the API: `created`, `exists`, or why one failed: `invalid_request`,
  `invalid_tar`, `too_large`, `digest_mismatch`, `conflict`, `limit`,
  `interrupted`, `build_failed`, `no_capacity`, `error`.
  `sandbox_shared_volume_publish_duration_seconds` times the publishes that
  created a volume.
- `sandbox_shared_volume_builds_total{result}` — the API's calls to runners to
  build a shared volume's image: `success`, `refused` (tried on another
  runner), a failed build's reason as in `sandbox_volume_builds_total`,
  `transport`, `error` (the volume store), or `unsupported` (a runner that
  can't build: `SANDBOX_API_VOLUME_BUILD` doesn't match the runners).
  `shared volume image built` logs the runner that built each image.
- `sandbox_shared_volume_sweep_removals_total{state}` and
  `sandbox_shared_volume_sweep_errors_total` — shared volumes the API's sweep
  removed (`failed` or `deleted`), and errors during sweeps. A removal that
  fails logs `shared volume sweep: purge failed` and is tried again on the next
  sweep; a sweep that runs out of its 5 minutes logs
  `shared volume sweep: out of time`.
- `sandbox_create_volumes_total{result}` — the volumes of each create the API
  saved: `attached`, or why one was left out, as `reason` in
  [API.md](API.md#post-sandboxes). `create sandbox: volume left out` logs each
  one left out. A runner that refuses volumes or echoes other ones fails the
  create: `create sandbox failed: runner control create` or
  `create sandbox failed: runner did not apply the requested volumes`. Check
  that `SANDBOX_API_VOLUME_BUILD` matches the runners.
- `sandbox_code_sandbox_drains_started_total` — code sandboxes that a delete
  with a grace period made draining, by
  [group](API.md#delete-codesandbox-groupsgroup), by
  [id](API.md#delete-codesandboxesid) or by
  [name](API.md#delete-codesandboxesnamesname). A repeated request adds
  nothing, and a request that fails adds nothing.
- `sandbox_code_sandbox_drains_ended_total{result}` — draining code sandboxes
  that the API deleted: `drained` (the code drainer, after the runner answered
  that its removal stopped no task), `timeout` (the code drainer, after the
  runner removed the sandbox at the end of the grace period, or the drain
  timeout sweep) or `other` (a client delete with no grace period, a create by
  name that deletes the sandbox as idle, or the idle sweeper). Each of these
  deletes holds the sandbox lock, so a sandbox counts one time. The result is
  what the API saw. The runner also answers that it stopped no task for a
  sandbox that it no longer has, and the sweep counts `timeout` for a sandbox
  whose tasks ended while no drain job ran, for example after an API restart.
  A sandbox does not count when a task output or task `DELETE` request finds
  that the runner no longer has it, and the API then removes its record.
  It does not count either when a delete with a grace period makes it
  draining while another delete of it is in progress: that delete read the
  sandbox before, and counts nothing.
- `sandbox_code_sandboxes_draining` — draining code sandboxes in the API
  store now. Each API replica that serves code sandboxes reports the number for all replicas, so read it
  with `max`, not `sum`.
- `sandbox_container_operation_duration_seconds{operation}` — the totals the
  steps add up to, a recovery's under `operation="recover"` like its steps.
- `sandbox_http_request_duration_seconds{role,route,method}` — end-to-end per
  route on both binaries.

Both binaries serve `/metrics` on the port that serves their API. The API can
move its own to a dedicated port with `SANDBOX_API_METRICS_LISTEN_ADDR`, which
also stops it recording its own scrapes as `route="/metrics"`.

Full list in [configuration.md](configuration.md#metrics).

### Placement spread

How evenly successful creates fall on the runners, from the runner metrics: `1`
is even. It is also above `1` when runners have different free slots, or one is
cordoned or full. Read it while the number of runners is steady. A runner with
no successful create since it started has no series, so it is not counted.

```promql
max(sum by (instance) (rate(sandbox_container_operations_total{role="runner",operation="create",result="success"}[5m])))
  / avg(sum by (instance) (rate(sandbox_container_operations_total{role="runner",operation="create",result="success"}[5m])))
```

### Code sandbox metrics

Only API replicas that serve code sandboxes report these metrics. They aggregate
all tenants. The group prefixes `e:`, `w:`, `p:` and `r:` give
`scope_type` values `execution`, `workflow`, `project` and `single_use`.
Missing, unrecognized or unavailable groups give `unknown`. No tenant, name or
scope key appears in these labels.

- `sandbox_code_sandboxes` counts stored code sandboxes by `state` (`ready` or `draining`). Each scrape runs one count query against the shared store on the scraped replica. Use `max`, not `sum`, across replicas. Empty groups disappear on the next scrape.
- `sandbox_code_sandbox_create_duration_seconds` measures successful creates from runner placement through saving the sandbox. It excludes idle sandbox teardown, reuse and concurrent waiters.
- `sandbox_code_requests_total` counts HTTP responses by `operation` (`create`, `submit`, `cancel`, `output`) and `outcome` (`created`, `reused`, `success`, `aborted`, `3xx`, `4xx`, `5xx`, `tenant_429`, `upstream_429`). Tenant limits run before sandbox lookup or body decoding, so `tenant_429` always has scope `unknown`. Upstream refusals use the stored group. Neither is counted in `4xx`.

New sandbox p95 in seconds and HTTP 429s per second:

```promql
histogram_quantile(0.95, sum by (le, scope_type) (rate(sandbox_code_sandbox_create_duration_seconds_bucket[5m])))

sum by (scope_type, outcome) (rate(sandbox_code_requests_total{outcome=~"tenant_429|upstream_429"}[5m]))
```

## TLS certificates

The API and the runner reload a renewed leaf from disk on the next handshake.
To follow a renewal through both processes:

- `tls certificate loaded` (`path`, `subject`, `serial`, `not_after`, `reload`):
  a certificate this process presents, logged once per process for each
  certificate it loads from a file.
- `tls certificate reload failed, keeping the previous certificate` (warning):
  the files changed but don't load. Logged again on each further change, and
  otherwise at most once a minute while they stay broken.
- `tls peer certificate first seen` (`subject`, `serial`, `not_after`): the first
  authenticated request or call in which the other side presented this
  certificate. The runner logs the API's client certificate (HTTP and control
  gRPC); the API logs the runner's server certificate (proxy and control gRPC).
- `http: TLS handshake error from <address>: …` (warning) on the API, with
  `SANDBOX_API_VOLUME_STORE=local`: the volume-objects listener refused a peer,
  for example one without a client certificate from the registration CA.
- On the registration stream, `runner registered` on the API carries
  `client_cert_serial` and `client_cert_not_after`, and `runner registration
  stream established` on the runner carries `server_cert_serial` and
  `server_cert_not_after`.

`serial` is formatted like `openssl x509 -serial`, so it compares directly with
the files. `sandbox_tls_certificate_expiry_timestamp_seconds{role,path}` (both
binaries) is the expiry of the certificate the process presents on its next
handshake. It picks up renewed files before every scrape, even while a
long-lived connection still uses the older certificate; if they don't load, it
stays at the previous certificate. Alert on it, for example when
`sandbox_tls_certificate_expiry_timestamp_seconds - time() < 7 * 86400`, to
catch a renewal that never reached the process as well as one that failed to
load.

## Working with the events

Both binaries log JSON to stdout, so the examples below work on any log stream —
`kubectl logs`, `journalctl -o cat`, or a log file from the e2e scripts.

A runner's journal is not pure JSON: the runtime shells out through `sudo` for
jail and network setup, and those lines land in the same unit. Select the events
you want with `grep` before handing anything to `jq`.

Everything one request touched, across both processes:

```sh
cat api.log runner.log | jq 'select(.trace_id == "4bf92f3577b34da6a3ce929d0e0e4736")'
```

The ten slowest wakes, with their step breakdown:

```sh
grep -a '"firecracker sandbox woke"' runner.log \
  | jq -s 'sort_by(-.total_ms) | .[:10]'
```

Percentiles for every step of an operation. This runs on a stream of any size
and prints a summary small enough to read over a remote shell:

```sh
grep -a '"firecracker sandbox created"' runner.log | jq -s '
  . as $e
  | (map(keys[] | select(endswith("_ms"))) | unique) as $steps
  | {n: length,
     steps: [$steps[] | . as $s
       | {key: $s, value: (($e | map(.[$s]) | sort) as $v
           | {p50: $v[(($v|length-1) * 0.5) | floor],
              p95: $v[(($v|length-1) * 0.95) | round],
              max: ($v | max)})}] | from_entries}'
```
