# Remote runtime operations

For operators of `runner-remote`. The contract is in [Remote runtime](remote-runtime.md) and the [adapter guide](remote-runtime-adapter-guide.md).

## Deploy

- Run a StatefulSet, or a Deployment with one replica and `strategy.type: Recreate`, with a fixed and unique `SANDBOX_RUNNER_ID` per runner. A rolling update starts the new pod before the old one stops, and two pods with one ID delete each other's sandboxes. Rules: [guide](remote-runtime-adapter-guide.md#rules-that-cost-people-time).
- At start and at shutdown the runner deletes the sandboxes with its `runner_id` label on the adapter. Shutdown takes up to 70 seconds: set `terminationGracePeriodSeconds` to at least 75 (the Kubernetes default is 30). A sooner kill leaves sandboxes, which the next start deletes.
- A failed delete (`remote runtime: delete after a failed create`, `remote runtime: delete after lost files`) leaves a sandbox that counts toward capacity until the next restart.

## Watch and alert

Set `SANDBOX_RUNNER_METRICS_ENABLED=true`, and `SANDBOX_API_METRICS_ENABLED=true` for the API. The runner serves `/metrics` on its HTTPS listener with no key and no client certificate, so restrict the port ([configuration.md](configuration.md#metrics)).

| Signal | Meaning | Alert when |
| --- | --- | --- |
| `sandbox_runners_registered` (API) | Runners registered with the API. | It is below the number of runners you run, for 5 minutes. |
| `GET /readyz` (runner) | `503` until the runner has asked `GetInfo` and deleted the sandboxes of an earlier run, and while `GetInfo` fails. `/healthz` only says that the process is up. A probe needs `scheme: HTTPS`. | It fails, or `healthy` is `false` in `GET /admin/runners` ([API](API.md#get-adminrunners)), for 5 minutes. |
| `sandbox_containers_active`, `sandbox_capacity_total` | Active: the sandboxes that the adapter lists with this runner's `runner_id`, stopped ones too; 0 if the adapter call fails (log `metrics: read runtime capacity`). `sandbox_containers_stopped` is always 0. Total: `SANDBOX_RUNNER_CAPACITY_TOTAL` (default 1000, 0 is unlimited). It is the limit only when the adapter's `capacity_total` is 0; otherwise the limit is the adapter's, shown by `GET /admin/runners`. | If the adapter's `capacity_total` is 0: `sandbox_containers_active >= sandbox_capacity_total and sandbox_capacity_total > 0`. Otherwise `capacity_used >= capacity_total` in `GET /admin/runners`. |
| `sandbox_create_placements_total{result}` (API) | `no_runner`: no runner was eligible. `exhausted`: runners refused with `CAPACITY_EXHAUSTED`. The API stops after 3 runners or 5 seconds. | `rate(sandbox_create_placements_total{result="no_runner"}[10m]) > 0`, and the same for `exhausted`. |
| `sandbox_container_operations_total{operation,result}` | A create refused for capacity counts as an `error`. | `sum by (instance) (rate(sandbox_container_operations_total{operation="create",result="error"}[10m])) / sum by (instance) (rate(sandbox_container_operations_total{operation="create"}[10m])) > 0.1` |
| `sandbox_tls_certificate_expiry_timestamp_seconds{role,path}` | Expiry of each certificate file the process loads: the adapter and daemon client pairs when set, and the runner's own server and registration client certificates ([cert-manager-k8s.md](cert-manager-k8s.md)). See [observability.md](observability.md#tls-certificates). | `sandbox_tls_certificate_expiry_timestamp_seconds{role="runner"} - time() < 7 * 86400` |

## When something breaks

| Symptom | Likely cause | What to check |
| --- | --- | --- |
| Not ready: `/readyz` gives `503` | The adapter is not reachable or refuses the token. Its certificate is not valid for the host in `SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR`, or not signed by the CA in `SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE`. Or `GetInfo` reports a `protocol_version` other than 1, or no `stop_keeps`. | `error` in `remote runtime: adapter not ready`, every 10 to 20 seconds until the first success. After that, the warning `runtime capacity failed`. |
| The runner exits at start | A setting is invalid, or a CA, certificate or key file is missing, does not parse, or does not match. | `error` in `create runtime`. A certificate and key that do not parse or match name no file: check each `_CERT_FILE` and `_KEY_FILE` pair. |
| A create fails or times out | The adapter refuses the create, or the daemon does not become healthy. A create has 3 minutes in all. | `error` in `remote runtime: create failed`. `create sandbox: ...` is the adapter's answer: read its log for that `sandbox_id`. `daemon not healthy: ...` ends with the daemon endpoint's last answer. |
| Requests to a sandbox get `502`, `400` or `413`, or long requests are cut | `502`: the gateway answered `401` or a redirect, so the `headers` or `base_url` are wrong. `400`, `413` or cut requests: the gateway breaks the rules for the daemon endpoint. | `proxy: daemon refused the endpoint's headers` or `proxy: daemon returned a redirect`. The rules are in the Daemon item of [Remote runtime](remote-runtime.md#rules-for-the-adapter). A `400` that says `failed to read request body` is the runner's limit `SANDBOX_RUNNER_MAX_FILE_BYTES` on uploads. |
| `503` `daemon temporarily unavailable`, or a TLS error to the daemon | The runner cannot connect to the daemon. With the daemon TLS settings set, a plain `http` `base_url` fails at once, and a failing certificate is retried until the budget ends. | `err` in `proxy: daemon request failed`. For a create or start, `error` in `remote runtime: create failed` or `remote runtime: daemon wait after wake failed`. |
| A sandbox answers `404` that the client did not delete | `stop_keeps` is `NOTHING`: the runner's own stop deletes the sandbox, so `404` is by design. Or the platform lost it (the adapter answered `GONE` or `NOT_FOUND`). Or a start reported `kept` `NOTHING` where `stop_keeps` is higher: the files are lost. Or the runner restarted ([Upgrade](#upgrade)). | `stop_keeps` in `GetInfo`, then the adapter log for that `sandbox_id`. |
| Creates fail with `CAPACITY_EXHAUSTED` while the runner has free capacity | The adapter has no room. Each runner counts only its own sandboxes and reports the adapter's whole `capacity_total`, so runners on one adapter each look free. | Set `SANDBOX_RUNNER_CAPACITY_TOTAL` on each runner and `capacity_total` 0 in the adapter, so that the sum fits the platform. |

## Certificates

| File | When the runner reads it | Renewal |
| --- | --- | --- |
| Adapter CA (`SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE`), daemon CA (`SANDBOX_RUNNER_REMOTE_DAEMON_CA_FILE`) | Once, at start. | A new CA needs a restart. First put the old and the new CA in one bundle and restart. Then change the certificates. Then drop the old CA at the next restart. |
| Client certificate and key for the adapter (`SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE`, `_KEY_FILE`) and the daemon (`SANDBOX_RUNNER_REMOTE_DAEMON_CERT_FILE`, `_KEY_FILE`) | At start, and on the next TLS handshake after the modification time of either file changes. | A new connection uses the renewed pair. If a pair does not load, the runner keeps the old one and logs `tls certificate reload failed, keeping the previous certificate`. |

The runner checks the server certificates of the adapter and of the gateway on each new connection, against the CAs above. Renew them under the same CA, and the runner needs nothing.

## Upgrade

- `runner-remote` and the sandbox image come from the same [release](RELEASE.md#service-release-docker-hub). Change `SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE` to that release's `n8nio/n8n-sandbox-service-sandbox` digest with the runner image.
- A restart deletes the runner's sandboxes ([Deploy](#deploy)). Their clients get `404`, and n8n creates new ones.
- To keep new sandboxes off a runner that you are about to restart, [cordon it](API.md#put-adminrunnersidcordon--delete-adminrunnersidcordon). Its running sandboxes stay until the restart, which clears the cordon. Restart one runner at a time and wait for `/readyz`.
- The runner reads `stop_keeps` from `GetInfo` once, at start. Restart the runners after an adapter change that changes `stop_keeps`.
- `protocol_version` in `GetInfo` is the contract version, 1 today. With another version, the runner stays not ready ([When something breaks](#when-something-breaks)). Within version 1, a new feature that an adapter must understand has a flag in `GetInfo`, and the runner uses it only if the adapter sets it. A breaking change is `remoteruntime.v2`. The contract is experimental until marked stable. Rules: [Remote runtime](remote-runtime.md).
