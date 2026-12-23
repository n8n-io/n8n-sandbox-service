import { randomUUID } from "node:crypto";
import { describe, expect, it } from "vitest";

export interface SandboxRequest {
  name: string;
  runtime: "n8n-js";
  runtimeVersion: string;
  maxConcurrency: number;
  memoryMb: number;
}

export interface Sandbox {
  id: string;
  name: string;
  created: boolean;
  state: string;
  limits: { maxConcurrency: number; memoryMb: number };
}

export interface TaskRequest {
  taskId: string;
  timeoutMs: number;
  code: string;
}

export interface TaskEvent {
  type: string;
  taskId: string;
}

/** Reject pre-stream errors with status and the API's numeric code and reason. */
export interface TaskApiClient {
  createSandbox(request: SandboxRequest): Promise<Sandbox>;
  deleteByName(name: string, gracePeriodSeconds?: number): Promise<void>;
  submit(id: string, task: TaskRequest): Promise<AsyncIterable<TaskEvent>>;
  cancel(id: string, taskId: string): Promise<void>;
}

function task(code = "return 42;", timeoutMs = 30_000): TaskRequest {
  return { taskId: `t_${randomUUID().replaceAll("-", "")}`, timeoutMs, code };
}

async function accepted(client: TaskApiClient, id: string, request: TaskRequest) {
  const events = await client.submit(id, request);
  const iterator = events[Symbol.asyncIterator]();
  const { taskId } = request;
  expect(await iterator.next()).toMatchObject({ done: false, value: { type: "accepted", taskId } });

  return {
    taskId,
    async expectTerminal(expected: object) {
      let event = await iterator.next();
      while (!event.done && event.value.type === "heartbeat") {
        expect(event.value.taskId).toBe(taskId);
        event = await iterator.next();
      }
      expect(event).toMatchObject({ done: false, value: { taskId, ...expected } });
      expect((await iterator.next()).done).toBe(true);
    },
  };
}

const success = { type: "done", result: { result: 42 } };
const running = "for (;;) {}";

export function taskApiV1Contract(createClient: () => TaskApiClient, runtimeVersion: string) {
  describe.sequential("Task API v1", () => {
    function scenario(
      title: string,
      run: (client: TaskApiClient, request: SandboxRequest) => Promise<void>,
    ) {
      it(title, { timeout: 90_000 }, async () => {
        const client = createClient();
        const name = `contract-${randomUUID()}`;
        try {
          await run(client, {
            name,
            runtime: "n8n-js",
            runtimeVersion,
            maxConcurrency: 1,
            memoryMb: 384,
          });
        } finally {
          // Delete by name to include draining sandboxes.
          await client.deleteByName(name);
        }
      });
    }

    scenario("concurrent creates share one sandbox", async (client, request) => {
      // Wait for all requests before cleanup, even if one fails.
      const results = await Promise.allSettled(
        Array.from({ length: 5 }, () => client.createSandbox(request)),
      );
      const sandboxes = results.map((result) => {
        if (result.status === "rejected") throw result.reason;
        return result.value;
      });
      expect(sandboxes.filter((sandbox) => sandbox.created)).toHaveLength(1);
      const { id } = sandboxes[0];
      expect(id).toMatch(/.+/);
      for (const sandbox of sandboxes) {
        expect(sandbox).toMatchObject({
          id,
          name: request.name,
          created: expect.any(Boolean),
          state: "ready",
          limits: { maxConcurrency: 1, memoryMb: request.memoryMb },
        });
      }
      await expect(client.createSandbox(request)).resolves.toMatchObject({ id, created: false });
    });

    scenario("different settings conflict for the same name", async (client, request) => {
      await client.createSandbox(request);
      await expect(client.createSandbox({ ...request, memoryMb: 256 })).rejects.toMatchObject({
        status: 409,
        reason: "sandbox_settings_mismatch",
      });
    });

    scenario("deletion frees the name and retires the old ID", async (client, request) => {
      const { id } = await client.createSandbox(request);
      await client.deleteByName(request.name);
      const replacement = await client.createSandbox(request);
      expect(replacement.created).toBe(true);
      expect(replacement.id).not.toBe(id);
      await expect(client.submit(id, task())).rejects.toMatchObject({ status: 404 });
    });

    scenario("draining frees the name but rejects tasks", async (client, request) => {
      const { id } = await client.createSandbox(request);
      const first = await accepted(client, id, task(running));
      await client.deleteByName(request.name, 60);
      await expect(client.submit(id, task())).rejects.toMatchObject({ status: 410 });
      const replacement = await client.createSandbox(request);
      expect(replacement.created).toBe(true);
      expect(replacement.id).not.toBe(id);
      await client.cancel(id, first.taskId);
      await first.expectTerminal({ type: "error", code: "cancelled" });
    });

    scenario("a full sandbox rejects until cancellation", async (client, request) => {
      const { id } = await client.createSandbox(request);
      const first = await accepted(client, id, task(running));
      await expect(client.submit(id, task())).rejects.toMatchObject({
        status: 429,
        code: 429,
        reason: "sandbox_full",
      });
      await client.cancel(id, first.taskId);
      await first.expectTerminal({ type: "error", code: "cancelled" });
      const next = await accepted(client, id, task());
      await next.expectTerminal(success);
    });

    scenario("invalid timeout is rejected before streaming", async (client, request) => {
      const { id } = await client.createSandbox(request);
      await expect(client.submit(id, task("return 42;", 0))).rejects.toMatchObject({ status: 400 });
    });

    for (const [title, input, terminal] of [
      ["returns a result", task(), success],
      [
        "reports a user error",
        task('throw new Error("boom");'),
        { type: "error", code: "user_error", userError: { message: "boom" } },
      ],
      ["reports a timeout", task(running, 1000), { type: "error", code: "timeout" }],
    ] as const) {
      scenario(title, async (client, request) => {
        const { id } = await client.createSandbox(request);
        const stream = await accepted(client, id, input);
        await stream.expectTerminal(terminal);
      });
    }
  });
}
