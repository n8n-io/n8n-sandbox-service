# Task API v1 contracts

Run against a disposable test stack with room for two 384 MiB code sandboxes. The [local stack](../docs/development.md#running-locally) publishes the `n8n-js` test runtime. It reads `code` from `task.json` and returns `{ result, console }`. These tests run JavaScript, including tasks that wait for cancellation or timeout.

```sh
# From the repository root, with the local stack running
cd contract-tests
pnpm install --frozen-lockfile
SANDBOX_API_KEY=test pnpm test
```

`SANDBOX_URL` defaults to `http://localhost:8080`. `SANDBOX_RUNTIME_VERSION` defaults to `0.0.0-e2e`. The HTTP adapter checks status codes and NDJSON framing without the SDK. Each test uses a unique name and deletes its sandboxes by name.

## Use the suite in another repository

`pnpm pack` builds an ESM package with the shared scenarios and types, not the HTTP adapter. Install the tarball as a dev dependency alongside Vitest 4.1.1 or later in the 4.x line. In a Vitest test file:

```ts
import { taskApiV1Contract } from "@n8n/sandbox-contract-tests/v1";
import { createClient } from "./adapter.js";

taskApiV1Contract(createClient, "0.0.0-e2e");
```

Return a `TaskApiClient` from `createClient`. Delegate to the client under test. Translate `TaskRequest.code` to the runtime input, keep the task ID and timeout, and return events as they arrive. Reject requests refused before streaming with `status` and the original `code` or `reason`. Do not retry refusals. Treat a missing name as success during cleanup.
