# Remote runtime operations

For the team that runs `runner-remote` with a finished adapter. The contract is in [Remote runtime](remote-runtime.md) and the [adapter guide](remote-runtime-adapter-guide.md); this page does not repeat it.

## Deploy

- Run a StatefulSet, or a Deployment with one replica and `strategy.type: Recreate`, with a fixed and unique `SANDBOX_RUNNER_ID` per runner. A rolling update starts the new pod before the old one stops, and two pods with one ID delete each other's sandboxes. The rules are in the [guide](remote-runtime-adapter-guide.md#rules-that-cost-people-time).
- The runner keeps its sandboxes in memory only. At start and at shutdown it lists the sandboxes with its `runner_id` label on the adapter and deletes them. Shutdown can take up to 70 seconds (30 for HTTP, 10 for gRPC, 30 for the deletes).
- A sandbox that the runner failed to delete, after a failed create or after a start that lost its files, stays on the platform and counts toward capacity until the next restart deletes it. The log lines are `remote runtime: delete after a failed create` and `remote runtime: delete after lost files`.

## Watch and alert

Set `SANDBOX_RUNNER_METRICS_ENABLED=true`, and `SANDBOX_API_METRICS_ENABLED=true` for the API. The runner serves `/metrics` on its HTTPS listener, with no key and no client certificate, so restrict the port ([configuration.md](configuration.md#metrics)). Logs and the other metrics are in [observability.md](observability.md).

| Signal | Meaning |
| --- | --- |
| `sandbox_runners_registered` (API) | Runners registered with the API. `GET /admin/runners` ([API](API.md#get-adminrunners)) lists each one with `healthy`, `cordoned`, `capacity_used` and `capacity_total`. |
| `GET /readyz` (runner) | `503` until the runner has asked `GetInfo` and deleted the sandboxes of an earlier run, and while `GetInfo` fails. `/healthz` only says the process is up. A probe needs `scheme: HTTPS`. |
| `sandbox_containers_active` | Sandboxes that the adapter lists with this runner's `runner_id`, stopped ones too. `sandbox_containers_stopped` is always 0. Each of the two gauges calls the adapter on every scrape (`GetInfo` and `ListSandboxes`, 5 seconds in all). If the call fails, the value is 0 and the runner logs `metrics: read runtime capacity`, up to twice for one scrape. |
| `sandbox_capacity_total` | The runner's `SANDBOX_RUNNER_CAPACITY_TOTAL`, read at start. It is the limit only when the adapter's `capacity_total` is 0. Otherwise the limit is the adapter's, which `GET /admin/runners` shows. |
| `sandbox_container_operations_total{operation,result}` | `operation` is `create`, `stop`, `delete`, `ensure_running` (a wake) or `recover` (a wake that finds less kept than `stop_keeps`); `result` is `success` or `error`. A call includes the adapter calls and the wait for the daemon. `sandbox_container_operation_duration_seconds{operation}` times them. |
| `sandbox_tls_certificate_expiry_timestamp_seconds{role,path}` | Expiry of each certificate file the runner loads. See [Certificates](#certificates). |

Suggested alerts:

| Alert on | Condition |
| --- | --- |
| A certificate expires soon | `sandbox_tls_certificate_expiry_timestamp_seconds{role="runner"} - time() < 7 * 86400`. One series for each file (`path`). |
| A runner is not registered | `sandbox_runners_registered` on the API is below the number of runners you run, for 5 minutes. |
| A runner is not ready | `/readyz` fails, or `healthy` is `false` in `GET /admin/runners`, for 5 minutes. Until its first success the runner logs `remote runtime: adapter not ready` every 10 to 20 seconds. The warning `runtime capacity failed` comes on each heartbeat while `GetInfo` or `ListSandboxes` fails, before and after that. |
| A runner is full | `sandbox_containers_active >= sandbox_capacity_total and sandbox_capacity_total > 0`, if the adapter's `capacity_total` is 0. `SANDBOX_RUNNER_CAPACITY_TOTAL` is 1000 by default, and 0 means unlimited. Otherwise `capacity_used >= capacity_total` in `GET /admin/runners`. |
| The API cannot place creates | On the API, `rate(sandbox_create_placements_total{result="no_runner"}[10m]) > 0` means that no runner was eligible: not seen within the heartbeat grace, not healthy, cordoned, or full by its last heartbeat. `rate(sandbox_create_placements_total{result="exhausted"}[10m]) > 0` means that runners refused with `CAPACITY_EXHAUSTED`. The API stops after 3 runners or 5 seconds. |
| Creates fail | `sum by (instance) (rate(sandbox_container_operations_total{operation="create",result="error"}[10m])) / sum by (instance) (rate(sandbox_container_operations_total{operation="create"}[10m])) > 0.1`. A create refused for capacity counts as an error. |

## When something breaks

| Symptom | Likely cause | What to check |
| --- | --- | --- |
| The runner is not ready, `/readyz` gives `503` | The adapter address is wrong or not reachable. Its certificate is not valid for the host of `SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR`, or not signed by the CA in `SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE`. The adapter refuses the bearer token. `GetInfo` reports a `protocol_version` other than 1, or no `stop_keeps`. `ListSandboxes` fails: the runner lists its sandboxes before it is ready. | The `error` of the log line `remote runtime: adapter not ready`. Two refusals read `adapter speaks protocol version N, the runner needs 1` and `adapter did not say what a stop keeps (stop_keeps)`. After the first success this line is not logged again. A later failure gives `/readyz` `503` `remote runtime adapter unavailable`, and the cause is in the warning `runtime capacity failed` and the debug line `remote runtime: adapter check failed`. |
| The runner exits at start | A setting is invalid: the image is not pinned by digest, the daemon TLS settings are not all or none, or a CA or certificate file is missing, or a CA, certificate or key does not parse or does not match. | The `error` of the log line `create runtime` names the variable or file. A client certificate and key that do not parse or match give `grpctls: load client key pair: tls: ...` and no file name, with `load the daemon TLS settings:` in front for the daemon pair. Check each `_CERT_FILE` and `_KEY_FILE` pair. |
| Every create fails | The adapter refuses the create, or the daemon does not become healthy. | The `error` of `remote runtime: create failed`: `create sandbox: ...` is the adapter's answer (see its log for that `sandbox_id`), `daemon not healthy: ...` is the wait for the daemon, and `adapter returned ...` means the daemon endpoint breaks the guide's rules. The runner then calls `DeleteSandbox`. |
| A create is slow or times out | A create has 3 minutes in all, for `CreateSandbox` (60 seconds an attempt) and the wait for the daemon. The runner polls `/healthz` every 200 ms, 3 seconds a probe, until it answers `200`. A slow image pull or a slow start on the platform uses the budget. | `sandbox_container_operation_duration_seconds{operation="create"}`. In `daemon not healthy: context deadline exceeded (last result: ...)`, the last result is what the daemon endpoint answered. Budgets: [Remote runtime](remote-runtime.md#rules-for-the-adapter), Retries. |
| Requests to a sandbox get `502` | The gateway answered a proxied request with `401` or a redirect: the `headers` or `base_url` of the daemon endpoint are wrong. | The log lines `proxy: daemon refused the endpoint's headers` and `proxy: daemon returned a redirect`, also with `exec proxy:`. A `403` is passed on. At create or start, a `401`, `403` or redirect fails the call. Header rules: [Remote runtime](remote-runtime.md#rules-for-the-adapter). |
| The gateway answers `400` or `413`, or long requests are cut | The gateway limits the body, buffers responses, or closes idle connections early. The runner passes on a gateway answer other than `401` and a redirect. | The gateway rules, in the Daemon item of [Remote runtime](remote-runtime.md#rules-for-the-adapter). A `400` that says `failed to read request body` is the runner's own limit, `SANDBOX_RUNNER_MAX_FILE_BYTES`, on uploads. |
| `503` `daemon temporarily unavailable`, or a TLS error to the daemon | The runner could not connect to the daemon, and the platform did not report the sandbox lost. For TLS: the three `SANDBOX_RUNNER_REMOTE_DAEMON_{CA,CERT,KEY}_FILE` settings are all or none. With them set, a plain `http` `base_url` fails at once with `the daemon endpoint must be https, because the runner's daemon TLS is configured`. A gateway certificate that does not chain to the daemon CA, or a client certificate that the gateway refuses, is retried until the budget ends. | The cause is in `err` of `proxy: daemon request failed`. For a create it is in `remote runtime: create failed`, and for a start in `remote runtime: daemon wait after wake failed`. |
| A sandbox answers `404` that the client did not delete | `stop_keeps` is `NOTHING`: the runner's own stop deletes the sandbox, so the next request gets `404` by design, and n8n creates a new one. Or the platform lost it: the adapter answered `GONE` or `NOT_FOUND` to `GetSandbox`, `StopSandbox` or `StartSandbox`. Or a start reported `kept` `NOTHING` where `stop_keeps` is higher: the files are lost, so the runner deletes the sandbox. Or the runner restarted. | `stop_keeps` in `GetInfo` first. Then the adapter log for that `sandbox_id`, and why the platform removed it. |
| Creates fail with `CAPACITY_EXHAUSTED` while the runner has free capacity | The adapter has no room. The runner counts only its own sandboxes, and each runner reports the adapter's whole `capacity_total`, so several runners on one adapter each look free while it is full. The API tries the other runners, then fails the create. | `sandbox_create_placements_total{result="exhausted"}`. Set `SANDBOX_RUNNER_CAPACITY_TOTAL` on each runner, and `capacity_total` 0 in the adapter, so that the sum fits the platform. |

## Certificates

| File | When the runner reads it | Renewal |
| --- | --- | --- |
| Adapter CA (`SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE`) and daemon CA (`SANDBOX_RUNNER_REMOTE_DAEMON_CA_FILE`) | Once, at start. | A new CA needs a restart. First put the old and the new CA in one bundle and restart, then change the certificates, then drop the old CA at the next restart. |
| Client certificate and key for the adapter (`SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE`, `_KEY_FILE`) and for the daemon (`SANDBOX_RUNNER_REMOTE_DAEMON_CERT_FILE`, `_KEY_FILE`) | At start: a pair that does not load stops the runner. Then on the next TLS handshake after the modification time of either file changes. | A new connection uses the renewed pair, and an open one keeps the old. A pair that does not load is not used: the runner keeps the old one and logs `tls certificate reload failed, keeping the previous certificate`. A reload logs `tls certificate loaded` with `reload` true. |
| Server certificate of the adapter, and of the gateway in front of the daemons | Checked on each new connection, against the CA above. | Renew it under the same CA, and the runner needs nothing. |

`sandbox_tls_certificate_expiry_timestamp_seconds` has one series for each certificate file the process loads. The adapter and daemon client pairs count only when they are set. The runner's own are its server certificate and its registration client certificate ([cert-manager-k8s.md](cert-manager-k8s.md)). It reads renewed files before each scrape, and keeps the old value if they do not load. See [observability.md](observability.md#tls-certificates).

## Upgrade

- `runner-remote` and the sandbox image come from the same [release](RELEASE.md#service-release-docker-hub). Change `SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE` to that release's `n8nio/n8n-sandbox-service-sandbox` digest in the same change as the runner image.
- A restart deletes the runner's sandboxes. Their clients get `404`, and n8n creates new ones. Set `terminationGracePeriodSeconds` to at least 75 seconds: shutdown takes up to 70, and the Kubernetes default is 30. A sooner kill leaves sandboxes, which the next start deletes.
- To keep new sandboxes off a runner that you are about to restart, [cordon it](API.md#put-adminrunnersidcordon--delete-adminrunnersidcordon). Its running sandboxes stay until the restart, which clears the cordon. Restart one runner at a time and wait for `/readyz`.
- The runner reads `stop_keeps` from `GetInfo` once, at start, and `capacity_total` on each heartbeat. Restart the runners after an adapter change that changes `stop_keeps`.
