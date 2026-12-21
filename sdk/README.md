# @n8n/sandbox-client

Client for the n8n sandbox service API.

## Install

```sh
pnpm add @n8n/sandbox-client
```

## Usage

```ts
import { SandboxClient } from '@n8n/sandbox-client';

const client = new SandboxClient({
  baseUrl: 'http://localhost:8080',
  apiKey: 'your-api-key',
});
```

### Retries (`retry` option)

By default the client retries transient failures: 3 extra attempts (four tries total), backoff with jitter, and HTTP statuses `429` and `503` (plus transport errors, represented as status `0`). `502` is not in the default retry set — the service uses it when repeating the same request is unlikely to help.

The service answers `429` when a tenant or a sandbox has too many requests in progress at once (see [API.md](https://github.com/n8n-io/n8n-sandbox-service/blob/main/docs/API.md#http-429--too-many-requests-in-progress)). It refuses such a request before it reaches the sandbox, so every method except `runCodeTask` is retried on a `429` (see [Code sandboxes](#code-sandboxes)).

- Turn off retries: `retry: { attempts: 0 }`.
- Tune backoff: `retry: { attempts: 5, baseDelayMs: 100, maxDelayMs: 30_000, jitter: false }`.
- Also retry other statuses (only if you accept the risk): `retry: { retryOnStatuses: [429, 502, 503] }`.
- Idempotent methods (`GET`, `HEAD`, `OPTIONS`, `PUT`, `DELETE`) use this policy automatically.
- On other statuses and transport errors, `POST` is retried only where the service makes it idempotent, such as `createSandbox` with an explicit `id`. Other `POST`s, such as appending to a file, are retried only on a `429`.
- `createSandbox` without an `id` is also retried on a `503` whose body has `reason: "no_capacity"`, or `"volume_store_unavailable"` when the call passes `volumes`: nothing was created (see [API.md](https://github.com/n8n-io/n8n-sandbox-service/blob/main/docs/API.md#post-sandboxes)). Once the retries run out, it throws a `SandboxServiceError` with that `reason`.

`exec` still has its own stream resume loop (`exec_id`, `POST` then `GET` follow): after a `503`, a transport error or a stream that ends early, it posts the same `exec_id` again, or resumes with `GET` once events have arrived. Constructor `retry` applies to each underlying HTTP call: `GET` resume lines benefit from the default policy, and an exec `POST` refused with `429` is re-posted with the same `exec_id`, which starts the command, or follows it if an earlier attempt started it. When those retries run out on a `429` while the command may be running, `exec` cancels it in the background and throws. It does not replace the exec event/state machine.

### Sandbox lifecycle

`createSandbox` requires an `egress` mode: `'public'` (the internet, minus private ranges), `'none'` (no outbound connection, DNS included) or `'bifrost'` (isolated network with a Bifrost relay at `/run/bifrost.sock` on opted-in Docker runners). It is fixed at creation and echoed on every sandbox record. Reconnecting by `id` with a different mode is refused by the API (`409`). If the API returns a sandbox that is not in the requested mode (it predates egress modes and ignored the field), `createSandbox` throws `EgressMismatchError` with its `sandboxId`.

```ts
// Create a sandbox
const sandbox = await client.createSandbox({ egress: 'public' });
console.log(sandbox.id); // UUID

// Create or reconnect to a deterministic sandbox (pass the egress it was created with)
const stableSandbox = await client.createSandbox({
  id: '550e8400-e29b-41d4-a716-446655440000',
  egress: 'public',
});

// No egress
const sealed = await client.createSandbox({ egress: 'none' });
console.log(sealed.egress); // "none"

// Ephemeral: deleted instead of stopped when idle (see API.md, POST /sandboxes)
const scratch = await client.createSandbox({ ephemeral: true, egress: 'public' });
console.log(scratch.ephemeral); // true

// Owner: the tenant id the key belongs to, or "__admin__" with an admin key.
// Undefined against a service from before the field existed.
console.log(scratch.tenantId);

// Read-only volumes: attached at creation (by name or sha256 digest), fixed for the sandbox's lifetime.
// Optional volumes that are missing or fail are left out with `attached: false` and a `reason`.
const withVolumes = await client.createSandbox({
  egress: 'public',
  volumes: [
    { name: 'n8n-assistant-2.45.5', mountPath: '/mnt/assistant', optional: true },
    { digest: 'sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08', mountPath: '/mnt/tools' },
  ],
});
console.log(withVolumes.volumes);

// Get sandbox info
const info = await client.getSandbox(sandbox.id);

// Delete sandbox
await client.deleteSandbox(sandbox.id);
```

### Request timeout (`requestTimeoutMs` option)

Each attempt of a request fails with a `RequestTimeoutError` when its response is not complete after `requestTimeoutMs`. The default is 5 minutes, which is longer than the 4 minutes the service waits for a sandbox create. Set `0` for no limit. The value must be an integer from `0` to `2147483647`.

```ts
const client = new SandboxClient({ baseUrl, apiKey, requestTimeoutMs: 30_000 });
```

A `RequestTimeoutError` is a `SandboxServiceError` with `status` `0`, so it is retried like a transport error. With the default retries, a request that is retried on transport errors (see [Retries](#retries-retry-option)) fails after four timeouts plus the backoff when the service does not answer. Other requests, such as `appendFile` or `createSandbox` without an `id`, fail at the first timeout. The service can complete a request that timed out.

The timeout covers the transfer of the body, so it also applies to file reads and writes. Set a higher value or `0` on a client that makes slow transfers.

The timeout does not apply to `exec`, `resumeExecution` and `runCodeTask`, because their responses are streams. For these, use their abort signal. It also does not apply to `writeFiles` and to the upload of `publishSharedVolume`, because the time of an upload depends on its size.

Each method that sends a request takes an optional `signal`, in its options object or in a last `options` argument. Aborting it stops the request and its retries, and the method fails with a `SandboxServiceError` with `status` `0`. The service can still complete a request that was sent.

```ts
await client.getSandbox(sandbox.id, { signal: AbortSignal.timeout(5_000) });
```

### Code sandboxes

`createCodeSandbox` returns the current code sandbox of a name, or creates one. It is idempotent on the name. On a `503`, it honours `Retry-After` up to 180 s per retry instead of using the normal backoff, so an idle sandbox can be replaced safely. The configured retry count and status list still apply. Aborting `signal` stops the request and its retries, and the create fails with a `SandboxServiceError` with `status` `0`. The service can still create the sandbox. A name whose sandbox has other settings fails with a `SandboxServiceError` with `status` `409` and `reason` `sandbox_settings_mismatch`. The create of a new sandbox fails with `status` `422` and `reason` `runtime_volume_not_found` if the runtime volume of its `runtime` and `runtimeVersion` is not published. A limit over the service maximum fails with `status` `400`. The sandbox returns the `limits` it runs with: only `memoryMb` is the value of the create.

```ts
const code = await client.createCodeSandbox({
  name: 'scope-1',
  group: 'abc:e:42',
  runtime: 'n8n-js',
  runtimeVersion: '2.42.0',
  maxConcurrency: 2,
  memoryMb: 512,
});
console.log(code.id, code.created);
```

`group` puts the sandbox in a group, for `deleteCodeSandboxGroup`. It follows the rule of `name`. `group` is not a setting: a create with another `group`, or without one, returns the current sandbox of the name, and that sandbox keeps its group.

`runCodeTask` sends a task as a streamed `multipart/form-data` body: the `spec` as JSON, then `taskInput` as the `task.json` input, then each binary input as a file with its `contentType` (default `application/octet-stream`). It resolves when the response starts, with the task's NDJSON events as they arrive: `accepted`, then a `heartbeat` every 5 seconds, then `done` or `error`.

```ts
const events = await client.runCodeTask(code.id, {
  spec: { taskId: 't_1', timeoutMs: 30_000 },
  taskInput: JSON.stringify(task),
  inputs: [{ path: 'bin/0', content: fs.createReadStream(file) }],
});
for await (const event of events) {
  if (event.type === 'done') console.log(event.result, event.outputs);
  if (event.type === 'error') console.log(event.code, event.message);
}
```

`spec.timeoutMs` is required and must be positive. The sandbox lowers a larger value to its maximum, which is 1 minute by default. A task that runs too long ends with an `error` event with code `timeout`.

`runCodeTask` is never retried, also not on a `429`, because a stream input cannot be sent twice. A refused task fails with a `SandboxServiceError` before any event. A refused task, or a task with invalid options, destroys its stream inputs. Open them again before you retry it. Ending the iteration early, or calling `return()` or `throw()` on the events, closes the event stream and stops the upload. Aborting `signal` does the same, and the next read fails with a `SandboxServiceError` with `status` `0`. A line that is not a JSON object with a known `type` fails the iteration with an `InvalidStreamEventError`.

`cancelCodeTask` cancels a running task. The task's stream then ends with an `error` event with code `cancelled`. For a finished task, it removes the task's output files. A task ID that the sandbox does not know fails with a `SandboxServiceError` with `status` `404`. A task ID that is not 1 to 128 letters, digits, `_` or `-` fails before any request. Closing the stream also cancels the task. A task that finishes before it stops sends its result instead. If the task does not stop within 5 seconds, the shared runtime of the sandbox is stopped at once. Its other tasks then end with an `error` event with code `crashed`, and later tasks in the sandbox fail.

```ts
await client.cancelCodeTask(code.id, 't_1');
```

`downloadCodeTaskOutput` downloads one output file of a finished task as a stream. Its `path` comes from the `outputs` of the task's `done` event. A file that the task no longer has, for example after `outputExpiresAt`, fails with `status` `404`. Aborting `signal` destroys the stream with `status` `0`. Retries stop when the response starts. A connection that fails later fails the stream with a Node.js error such as `ECONNRESET`, not a `SandboxServiceError`.

`deleteCodeTaskOutputs` deletes the output files of a task before they expire. It also cancels a task that still runs, and treats a 404 as success.

```ts
import { pipeline } from 'node:stream/promises';

const file = await client.downloadCodeTaskOutput(code.id, 't_1', 'result.json');
await pipeline(file, fs.createWriteStream('result.json'));
await client.deleteCodeTaskOutputs(code.id, 't_1');
```

A sandbox ID that is not a UUID, or an output path that the service does not accept, fails before any request.

`deleteCodeSandbox` deletes a code sandbox by id. `deleteCodeSandboxByName` deletes all code sandboxes of a name, draining ones too. Both stop all tasks of the deleted sandboxes, and both treat a 404 as success.

```ts
await client.deleteCodeSandbox(code.id);
await client.deleteCodeSandboxByName('scope-1');
```

`deleteCodeSandboxGroup` deletes all code sandboxes of the caller's tenant that have a group, and stops all their tasks. With a `gracePeriodSeconds` above 0 (a whole number, at most 1800), the service makes the sandboxes draining and the method resolves at once. The names of these sandboxes are then free, so the next create of such a name makes a new sandbox. A draining sandbox takes no new task and finishes its running tasks, then the service deletes it. If the grace period ends first, the service deletes the sandbox then, and this stops its tasks. A group with no sandbox is not an error. A 404 is an error: the service answers it only when it does not have the route. A repeated delete is safe, so it is retried like any idempotent method.

```ts
await client.deleteCodeSandboxGroup('abc:e:42', { gracePeriodSeconds: 300 });
```

`deleteCodeSandbox` and `deleteCodeSandboxByName` take `gracePeriodSeconds` too. Above 0, the sandbox becomes draining as above. By name, it is the sandbox that holds the name. A service that does not know the option on these routes deletes the sandboxes at once.

```ts
await client.deleteCodeSandbox(code.id, { gracePeriodSeconds: 300 });
await client.deleteCodeSandboxByName('scope-1', { gracePeriodSeconds: 300 });
```

### Shared volumes

Shared volume routes require an admin or volume publisher key (tenant keys receive `403`). `publishSharedVolume` publishes a tar, plain or gzip-compressed, as a [shared volume](https://github.com/n8n-io/n8n-sandbox-service/blob/main/docs/API.md#shared-volumes). Pass either `tarPath` with its `digest` (streams from disk) or in-memory `body` bytes (the service hashes the bytes as sent; `digest` is computed when omitted and verified when provided).

```ts
// Publish from disk (streams the file)
const { created, volume } = await client.publishSharedVolume({
  digest: 'sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08',
  name: 'n8n-assistant-2.45.5',
  tarPath: '/path/to/bundle.tar',
});

// Or publish bytes in memory (digest computed automatically)
await client.publishSharedVolume({ body: tarBytes, name: 'n8n-assistant-2.45.5' });

// Look up by digest or by name, and delete (404 treated as success)
const fetched = await client.getSharedVolume(volume.digest);
const [byName] = await client.listSharedVolumes({ name: 'n8n-assistant-2.45.5' });
await client.deleteSharedVolume(volume.digest);
```

`publishSharedVolume` first asks the service for the digest. When the service already has it with the same name (or no `name` is given), it skips the upload and returns `created: false`; if it has another name, it fails with `name_mismatch` without uploading. Otherwise it uploads with no request timeout.

Uploads retry on `409 publish_in_progress`, `429`, `503` (`no_capacity`, `publish_interrupted`) and transport errors, honouring `Retry-After` up to 60 s within `retry.attempts`. The `429` and `503` retries follow `retry.retryOnStatuses` (which defaults to `[429, 503]`). Aborting `signal` stops the requests and their retries. `listSharedVolumes` also takes a `signal`.

### Execute commands

```ts
const result = await client.exec(sandbox.id, {
  command: 'echo hello world',
  env: { NODE_ENV: 'production' },
  workdir: '/home/user',
  timeoutMs: 30_000,
});

console.log(result.stdout);          // "hello world\n"
console.log(result.exitCode);        // 0
console.log(result.success);         // true
console.log(result.executionTimeMs); // 42
```

Stream output as it arrives:

```ts
const result = await client.exec(sandbox.id, {
  command: 'npm install',
  onStdout: (data) => process.stdout.write(data),
  onStderr: (data) => process.stderr.write(data),
});
```

Cancel a running command:

```ts
const controller = new AbortController();
setTimeout(() => controller.abort(), 5000);

const result = await client.exec(sandbox.id, {
  command: 'sleep 60',
  signal: controller.signal,
});
```

### File operations

```ts
// Write a file
await client.writeFile(sandbox.id, '/home/user/hello.txt', 'Hello, world!');

// Write without overwriting
await client.writeFile(sandbox.id, '/home/user/hello.txt', 'new content', false);

// Write many files in one request (one gzipped tar, parent directories created).
// Files are written in order; if one fails, the ones before it stay written.
await client.writeFiles(sandbox.id, [
  { path: '/home/user/src/index.ts', content: 'export {};' },
  { path: '/home/user/src/lib/util.ts', content: 'export const x = 1;' },
]);

// Read a file
const buf = await client.readFile(sandbox.id, '/home/user/hello.txt');
console.log(buf.toString());

// Append to a file
await client.appendFile(sandbox.id, '/home/user/log.txt', 'new line\n');

// Delete a file
await client.deleteFile(sandbox.id, '/home/user/hello.txt');

// Delete a directory recursively
await client.deleteFile(sandbox.id, '/home/user/node_modules', { recursive: true });

// Create a directory
await client.mkdir(sandbox.id, '/home/user/src/components', true);

// List files
const files = await client.listFiles(sandbox.id, {
  path: '/home/user/src',
  recursive: true,
  extension: '.ts',
});

// Get file metadata
const stat = await client.stat(sandbox.id, '/home/user/hello.txt');
console.log(stat.size, stat.type); // 13 "file"

// Copy a file
await client.copyFile(sandbox.id, {
  src: '/home/user/hello.txt',
  dest: '/tmp/hello-copy.txt',
});

// Move / rename a file
await client.moveFile(sandbox.id, {
  src: '/tmp/hello-copy.txt',
  dest: '/tmp/renamed.txt',
});
```

### Error handling

All API errors throw `SandboxServiceError`:

```ts
import { SandboxServiceError } from '@n8n/sandbox-client';

try {
  await client.getSandbox('nonexistent-id');
} catch (err) {
  if (err instanceof SandboxServiceError) {
    console.log(err.status);  // 404
    console.log(err.message); // "sandbox not found"
  }
}
```

`deleteSandbox` treats HTTP 404 as success (already gone), so a retried delete after a dropped `204` does not fail.

The client never follows redirects: a 3xx is thrown as `SandboxServiceError` like any other non-2xx, so the API key is never re-sent to a different host. Point `baseUrl` at the service directly, not at something that redirects to it.

### Sandbox restarts

If a sandbox's guest crashes, the service recovers it by rebooting its filesystem and then fails the request that triggered the recovery with `SandboxCrashedError` (HTTP 409). The files are intact; everything that was in memory is not. Retry the request once — the sandbox is already running again — and relaunch whatever it was running in the background:

```ts
import { SandboxCrashedError } from '@n8n/sandbox-client';

try {
  return await client.exec(sandboxId, { command: 'curl -s localhost:3000' });
} catch (err) {
  if (err instanceof SandboxCrashedError) {
    // Files survived; the dev server this depends on did not.
    await client.exec(sandboxId, { command: 'npm run dev &' });
    return await client.exec(sandboxId, { command: 'curl -s localhost:3000' });
  }
  throw err;
}
```

It is never retried automatically: an invisible retry would hide the loss. After a restart, a completed execution is no longer readable (`resumeExecution` throws a 404 `SandboxServiceError`).

An idle stop can also lose memory (on the Docker runtime a stopped container is restarted, not resumed) but raises no `SandboxCrashedError`; it shows as `status: "stopped"` in `getSandbox`, whereas a crash leaves `status` at `running`. Details: [API.md](https://github.com/n8n-io/n8n-sandbox-service/blob/main/docs/API.md#http-409-sandbox_restarted--the-sandbox-came-back-without-its-memory).

## Breaking change in 1.0

`createSandbox(options)` now requires `options.egress`. Pass `egress: 'public'` to keep the 0.x behaviour. `SandboxRecord` gains `egress`. Reconnecting by `id` with a different `egress` fails (`409`).

## Development

```sh
pnpm install
pnpm build       # Build CJS + ESM + types
pnpm typecheck   # Type-check without emitting
pnpm test        # Run tests once
pnpm test:dev    # Run tests in watch mode
```
