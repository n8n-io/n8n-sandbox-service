import { randomUUID } from "node:crypto";
import { createReadStream } from "node:fs";
import type { IncomingMessage, ServerResponse } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { PassThrough, Readable } from "node:stream";
import { getEventListeners, once } from "node:events";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  cancelCodeTask,
  createCodeSandbox,
  deleteCodeSandbox,
  deleteCodeSandboxByName,
  deleteCodeSandboxGroup,
  deleteCodeTaskOutputs,
  downloadCodeTaskOutput,
  runCodeTask,
} from "../../src/code-tasks/code-sandboxes.js";
import {
  InvalidStreamEventError,
  RequestTimeoutError,
  SandboxServiceError,
} from "../../src/errors.js";
import { HttpClient } from "../../src/http.js";
import type { CreateCodeSandboxOptions } from "../../src/code-tasks/types.js";
import { startTestServer, type TestServer } from "../helpers.js";

const options: CreateCodeSandboxOptions = {
  name: "scope-1",
  runtime: "n8n-js",
  runtimeVersion: "2.42.0",
  maxConcurrency: 2,
  memoryMb: 1024,
  idleTimeoutMs: 30000,
};
const sandbox = {
  id: "11111111-1111-4111-8111-111111111111",
  name: "scope-1",
  created: true,
  state: "ready",
  limits: { maxConcurrency: 1, memoryMb: 1024, idleTimeoutMs: 30000 },
};

type Answer = { status: number; body: unknown; headers?: Record<string, string> };

/** A server that counts its requests and never answers them. */
async function startSilentServer(): Promise<TestServer & { hits: () => number }> {
  let hits = 0;
  const silent = await startTestServer(() => {
    hits += 1;
  });
  return {
    ...silent,
    hits: () => hits,
    close: async () => {
      silent.server.closeAllConnections();
      await silent.close();
    },
  };
}

describe("createCodeSandbox", () => {
  let server: TestServer | undefined;
  let requests: { method?: string; url?: string; body: unknown }[] = [];

  afterEach(async () => {
    await server?.close();
    server = undefined;
    requests = [];
  });

  /** Answers the nth request (1-based) with answer(n). */
  async function client(answer: (n: number) => Answer): Promise<HttpClient> {
    server = await startTestServer((req, res) => {
      let raw = "";
      req.on("data", (chunk) => (raw += chunk));
      req.on("end", () => {
        requests.push({ method: req.method, url: req.url, body: JSON.parse(raw) });
        const { status, body, headers } = answer(requests.length);
        res.writeHead(status, { "Content-Type": "application/json", ...headers });
        res.end(JSON.stringify(body));
      });
    });
    return new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
  }

  it("posts the settings and returns the sandbox", async () => {
    const http = await client(() => ({ status: 201, body: sandbox }));

    await expect(createCodeSandbox(http, options)).resolves.toEqual(sandbox);
    expect(requests).toEqual([{ method: "POST", url: "/code/sandboxes", body: options }]);
  });

  it("sends the group", async () => {
    const http = await client(() => ({ status: 201, body: sandbox }));

    await createCodeSandbox(http, { ...options, group: "abc:e:42" });
    expect(requests).toEqual([
      { method: "POST", url: "/code/sandboxes", body: { ...options, group: "abc:e:42" } },
    ]);
  });

  it("repeats the create on a 503, since it is idempotent on the name", async () => {
    const http = await client((n) =>
      n === 1
        ? { status: 503, body: { error: "at capacity", code: 503, reason: "no_capacity" } }
        : { status: 200, body: { ...sandbox, created: false } },
    );

    await expect(createCodeSandbox(http, options)).resolves.toMatchObject({ created: false });
    expect(requests).toHaveLength(2);
  });

  it("throws on other settings for the name", async () => {
    const http = await client(() => ({
      status: 409,
      body: {
        error: "sandbox name exists with other settings",
        code: 409,
        reason: "sandbox_settings_mismatch",
      },
    }));

    await expect(createCodeSandbox(http, options)).rejects.toMatchObject({
      status: 409,
      reason: "sandbox_settings_mismatch",
    });
    expect(requests).toHaveLength(1);
  });

  it("waits for Retry-After before retrying an idle sandbox create", async () => {
    const http = await client((n) =>
      n === 1
        ? { status: 503, headers: { "Retry-After": "1" }, body: { error: "pending activity" } }
        : { status: 201, body: sandbox },
    );
    const start = performance.now();
    await expect(createCodeSandbox(http, options)).resolves.toEqual(sandbox);
    expect(performance.now() - start).toBeGreaterThanOrEqual(990);
    expect(requests).toHaveLength(2);
  });

  it("can abort the full Retry-After wait before another create", async () => {
    const http = await client(() => ({
      status: 503,
      headers: { "Retry-After": "25" },
      body: { error: "pending activity" },
    }));
    const controller = new AbortController();
    const timer = vi.spyOn(globalThis, "setTimeout");
    const create = createCodeSandbox(http, { ...options, signal: controller.signal });
    try {
      await vi.waitFor(() => expect(timer).toHaveBeenCalledWith(expect.any(Function), 25_000));
    } finally {
      timer.mockRestore();
      controller.abort();
      await expect(create).rejects.toMatchObject({ status: 0 });
    }
    expect(requests).toHaveLength(1);
  });

  it("does not send the signal to the service", async () => {
    const http = await client(() => ({ status: 201, body: sandbox }));

    await createCodeSandbox(http, { ...options, signal: new AbortController().signal });
    expect(requests).toEqual([{ method: "POST", url: "/code/sandboxes", body: options }]);
  });

  it("fails after the request timeout when the service does not answer", async () => {
    const silent = await startSilentServer();
    server = silent;
    const http = new HttpClient(silent.baseUrl, "key", { attempts: 1, baseDelayMs: 0 }, 30);

    await expect(createCodeSandbox(http, options)).rejects.toBeInstanceOf(RequestTimeoutError);
    expect(silent.hits()).toBe(2);
  });

  it("stops the wait and the retries when the signal aborts", async () => {
    const silent = await startSilentServer();
    server = silent;
    const http = new HttpClient(silent.baseUrl, "key", { baseDelayMs: 0 }, 60_000);
    const controller = new AbortController();
    const create = createCodeSandbox(http, { ...options, signal: controller.signal });
    await vi.waitFor(() => expect(silent.hits()).toBe(1));
    controller.abort();

    const error: unknown = await create.catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect(error).not.toBeInstanceOf(RequestTimeoutError);
    expect(error).toMatchObject({ status: 0 });
    expect(silent.hits()).toBe(1);
  });

  it("sends no request when the signal is already aborted", async () => {
    const silent = await startSilentServer();
    server = silent;
    const http = new HttpClient(silent.baseUrl, "key", { baseDelayMs: 0 });

    await expect(
      createCodeSandbox(http, { ...options, signal: AbortSignal.abort() }),
    ).rejects.toMatchObject({ status: 0 });
    expect(silent.hits()).toBe(0);
  });
});

describe("deleteCodeSandbox and deleteCodeSandboxByName", () => {
  let server: TestServer | undefined;
  let requests: { method?: string; url?: string }[] = [];

  afterEach(async () => {
    await server?.close();
    server = undefined;
    requests = [];
  });

  /** Answers every request with status. */
  async function client(status: number): Promise<HttpClient> {
    server = await startTestServer((req, res) => {
      requests.push({ method: req.method, url: req.url });
      if (status === 204 || status === 202) {
        res.writeHead(status);
        res.end();
        return;
      }
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "failed", code: status }));
    });
    return new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
  }

  it("deletes by id", async () => {
    const http = await client(204);

    await expect(deleteCodeSandbox(http, sandbox.id)).resolves.toBeUndefined();
    expect(requests).toEqual([{ method: "DELETE", url: `/code/sandboxes/${sandbox.id}` }]);
  });

  it.each([0, 300])("deletes by id with a grace period of %d seconds", async (seconds) => {
    const http = await client(seconds === 0 ? 204 : 202);

    await expect(
      deleteCodeSandbox(http, sandbox.id, { gracePeriodSeconds: seconds }),
    ).resolves.toBeUndefined();
    expect(requests).toEqual([
      { method: "DELETE", url: `/code/sandboxes/${sandbox.id}?gracePeriodSeconds=${seconds}` },
    ]);
  });

  it("deletes by name and encodes the name", async () => {
    const http = await client(204);

    await expect(deleteCodeSandboxByName(http, "wf:1")).resolves.toBeUndefined();
    expect(requests).toEqual([{ method: "DELETE", url: "/code/sandboxes/names/wf%3A1" }]);
  });

  it.each([0, 300])("deletes by name with a grace period of %d seconds", async (seconds) => {
    const http = await client(seconds === 0 ? 204 : 202);

    await expect(
      deleteCodeSandboxByName(http, "wf:1", { gracePeriodSeconds: seconds }),
    ).resolves.toBeUndefined();
    expect(requests).toEqual([
      { method: "DELETE", url: `/code/sandboxes/names/wf%3A1?gracePeriodSeconds=${seconds}` },
    ]);
  });

  it("sends an uppercase sandbox ID in lowercase", async () => {
    const http = await client(204);

    await deleteCodeSandbox(http, sandbox.id.replace(/1/g, "A"));
    expect(requests).toEqual([
      { method: "DELETE", url: `/code/sandboxes/${sandbox.id.replace(/1/g, "a")}` },
    ]);
  });

  it.each(["", "..", "not-a-uuid"])("rejects sandbox ID %j without a request", async (id) => {
    const http = await client(404);

    await expect(deleteCodeSandbox(http, id)).rejects.toThrow("Invalid sandbox ID");
    expect(requests).toEqual([]);
  });

  it("treats 404 as success", async () => {
    const http = await client(404);

    await expect(deleteCodeSandbox(http, sandbox.id)).resolves.toBeUndefined();
    await expect(
      deleteCodeSandbox(http, sandbox.id, { gracePeriodSeconds: 300 }),
    ).resolves.toBeUndefined();
    await expect(deleteCodeSandboxByName(http, "scope-1")).resolves.toBeUndefined();
    await expect(
      deleteCodeSandboxByName(http, "scope-1", { gracePeriodSeconds: 300 }),
    ).resolves.toBeUndefined();
  });

  it("throws on other errors", async () => {
    const http = await client(502);

    await expect(deleteCodeSandbox(http, sandbox.id)).rejects.toMatchObject({ status: 502 });
    await expect(
      deleteCodeSandbox(http, sandbox.id, { gracePeriodSeconds: 300 }),
    ).rejects.toMatchObject({ status: 502 });
    await expect(deleteCodeSandboxByName(http, "scope-1")).rejects.toMatchObject({ status: 502 });
    await expect(
      deleteCodeSandboxByName(http, "scope-1", { gracePeriodSeconds: 300 }),
    ).rejects.toMatchObject({ status: 502 });
  });

  it.each([
    ["deleteCodeSandbox", async (http: HttpClient) => deleteCodeSandbox(http, sandbox.id)],
    [
      "deleteCodeSandboxByName",
      async (http: HttpClient) => deleteCodeSandboxByName(http, "scope-1"),
    ],
  ])("%s fails after the request timeout when the service does not answer", async (_name, del) => {
    const silent = await startSilentServer();
    server = silent;
    const http = new HttpClient(silent.baseUrl, "key", { attempts: 0 }, 30);

    await expect(del(http)).rejects.toBeInstanceOf(RequestTimeoutError);
    expect(silent.hits()).toBe(1);
  });
});

describe("deleteCodeSandboxGroup", () => {
  let server: TestServer | undefined;
  let requests: { method?: string; url?: string }[] = [];

  afterEach(async () => {
    await server?.close();
    server = undefined;
    requests = [];
  });

  /** Answers each attempt (1-based) with the status `statusOf(attempt)`. */
  async function client(statusOf: (attempt: number) => number): Promise<HttpClient> {
    server = await startTestServer((request, response) => {
      requests.push({ method: request.method, url: request.url });
      const status = statusOf(requests.length);
      if (status === 204 || status === 202) {
        response.writeHead(status);
        response.end();
        return;
      }
      response.writeHead(status, { "Content-Type": "application/json" });
      response.end(JSON.stringify({ error: "failed", code: status }));
    });
    return new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
  }

  it("deletes the group with no query when it has no grace period", async () => {
    const http = await client(() => 204);

    await expect(deleteCodeSandboxGroup(http, "abc:e:42")).resolves.toBeUndefined();
    expect(requests).toEqual([{ method: "DELETE", url: "/code/sandbox-groups/abc%3Ae%3A42" }]);
  });

  it.each([0, 300, 1800])("sends a grace period of %d seconds", async (gracePeriodSeconds) => {
    const http = await client(() => (gracePeriodSeconds === 0 ? 204 : 202));

    await expect(
      deleteCodeSandboxGroup(http, "abc:e:42", { gracePeriodSeconds }),
    ).resolves.toBeUndefined();
    expect(requests).toEqual([
      {
        method: "DELETE",
        url: `/code/sandbox-groups/abc%3Ae%3A42?gracePeriodSeconds=${gracePeriodSeconds}`,
      },
    ]);
  });

  it("repeats the delete on a 503, since a repeated delete is safe", async () => {
    const http = await client((attempt) => (attempt === 1 ? 503 : 202));

    await expect(
      deleteCodeSandboxGroup(http, "abc:e:42", { gracePeriodSeconds: 300 }),
    ).resolves.toBeUndefined();
    expect(requests).toHaveLength(2);
  });

  it("sends the grace period as it is and throws the error of the service that refuses it", async () => {
    const http = await client(() => 400);

    const error: unknown = await deleteCodeSandboxGroup(http, "abc:e:42", {
      gracePeriodSeconds: 1.5,
    }).catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect(error).toMatchObject({ status: 400, message: "failed" });
    expect(requests).toEqual([
      { method: "DELETE", url: "/code/sandbox-groups/abc%3Ae%3A42?gracePeriodSeconds=1.5" },
    ]);
  });

  it("throws on a 404, which only a service without the route answers", async () => {
    const http = await client(() => 404);

    await expect(deleteCodeSandboxGroup(http, "abc:e:42")).rejects.toMatchObject({ status: 404 });
  });

  it("fails after the request timeout when the service does not answer", async () => {
    const silent = await startSilentServer();
    server = silent;
    const http = new HttpClient(silent.baseUrl, "key", { attempts: 1, baseDelayMs: 0 }, 30);

    await expect(deleteCodeSandboxGroup(http, "abc:e:42")).rejects.toBeInstanceOf(
      RequestTimeoutError,
    );
    expect(silent.hits()).toBe(2);
  });
});

describe("cancelCodeTask", () => {
  let server: TestServer | undefined;

  afterEach(async () => {
    await server?.close();
    server = undefined;
  });

  it("sends a DELETE for the task", async () => {
    const requests: { method?: string; url?: string }[] = [];
    server = await startTestServer((req, res) => {
      requests.push({ method: req.method, url: req.url });
      res.writeHead(202);
      res.end();
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    await expect(cancelCodeTask(http, sandbox.id, "t_1")).resolves.toBeUndefined();
    expect(requests).toEqual([
      { method: "DELETE", url: `/code/sandboxes/${sandbox.id}/tasks/t_1` },
    ]);
  });

  it("throws when the task is not running", async () => {
    server = await startTestServer((_req, res) => {
      res.writeHead(404, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "task not running", code: 404, reason: "not_found" }));
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    await expect(cancelCodeTask(http, sandbox.id, "t_1")).rejects.toMatchObject({
      status: 404,
      code: 404,
      reason: "not_found",
      message: "task not running",
    });
  });

  it.each(["", "..", `../../${sandbox.id}`, "a/b", "x".repeat(129)])(
    "rejects task ID %j without a request",
    async (taskId) => {
      let requested = false;
      server = await startTestServer((_req, res) => {
        requested = true;
        res.writeHead(202);
        res.end();
      });
      const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

      await expect(cancelCodeTask(http, sandbox.id, taskId)).rejects.toThrow("Invalid task ID");
      expect(requested).toBe(false);
    },
  );
});

describe("downloadCodeTaskOutput", () => {
  let server: TestServer | undefined;

  afterEach(async () => {
    vi.restoreAllMocks();
    await server?.close();
    server = undefined;
  });

  async function readAll(stream: Readable): Promise<string> {
    const chunks: Buffer[] = [];
    for await (const chunk of stream) {
      chunks.push(Buffer.from(chunk));
    }
    return Buffer.concat(chunks).toString("utf-8");
  }

  it("gets the output file and streams its content", async () => {
    const requests: { method?: string; url?: string }[] = [];
    server = await startTestServer((req, res) => {
      requests.push({ method: req.method, url: req.url });
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.end("file content");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    const stream = await downloadCodeTaskOutput(http, sandbox.id, "t_1", "bin/a b#?.txt");
    expect(await readAll(stream)).toBe("file content");
    expect(requests).toEqual([
      { method: "GET", url: `/code/sandboxes/${sandbox.id}/tasks/t_1/outputs/bin/a%20b%23%3F.txt` },
    ]);
  });

  it("starts the stream before the whole file arrives", async () => {
    let finish: (() => void) | undefined;
    server = await startTestServer((_req, res) => {
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.write("first");
      finish = () => res.end("last");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    const stream = await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json");
    const [first] = await once(stream, "data");
    expect(String(first)).toBe("first");
    finish?.();
    expect(await readAll(stream)).toBe("last");
  });

  it("throws when the task has no such output file", async () => {
    server = await startTestServer((_req, res) => {
      res.writeHead(404, { "Content-Type": "text/plain" });
      res.end("404 page not found");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    await expect(
      downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json"),
    ).rejects.toMatchObject({
      status: 404,
    });
  });

  it("retries a 503, since a GET is idempotent", async () => {
    let hits = 0;
    server = await startTestServer((_req, res) => {
      hits += 1;
      if (hits === 1) {
        res.writeHead(503);
        res.end();
        return;
      }
      res.writeHead(200);
      res.end("ok");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    expect(
      await readAll(await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json")),
    ).toBe("ok");
    expect(hits).toBe(2);
  });

  it("fails the stream when the signal aborts", async () => {
    server = await startTestServer((_req, res) => {
      res.writeHead(200);
      res.write("first");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
    const controller = new AbortController();

    const stream = await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", {
      signal: controller.signal,
    });
    controller.abort();
    await expect(readAll(stream)).rejects.toMatchObject({ status: 0 });
  });

  it("fails a waiting read and closes the connection when the signal aborts", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    server = await startTestServer((_req, res) => {
      res.on("close", () => closed());
      res.writeHead(200);
      res.write("first");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
    const controller = new AbortController();

    const stream = await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", {
      signal: controller.signal,
    });
    const chunks = stream[Symbol.asyncIterator]();
    await chunks.next();
    const waitingRead = chunks.next();
    controller.abort();

    await expect(waitingRead).rejects.toMatchObject({ status: 0 });
    await responseClosed;
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(0);
  });

  it("rejects without a request when the signal has already aborted", async () => {
    let requested = false;
    server = await startTestServer((_req, res) => {
      requested = true;
      res.writeHead(200);
      res.end("ok");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
    const controller = new AbortController();
    controller.abort();

    await expect(
      downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", { signal: controller.signal }),
    ).rejects.toMatchObject({ status: 0 });
    expect(requested).toBe(false);
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(0);
  });

  it("rejects and closes the connection when the signal aborts before the response starts", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    const controller = new AbortController();
    server = await startTestServer((_req, res) => {
      res.on("close", () => closed());
      controller.abort();
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    await expect(
      downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", { signal: controller.signal }),
    ).rejects.toMatchObject({ status: 0 });
    await responseClosed;
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(0);
  });

  it("stops the retries when the signal aborts between two attempts", async () => {
    let hits = 0;
    const controller = new AbortController();
    server = await startTestServer((_req, res) => {
      hits += 1;
      res.writeHead(503);
      res.end();
    });
    const retryDelayMs = 54_321;
    const http = new HttpClient(server.baseUrl, "key", {
      baseDelayMs: retryDelayMs,
      maxDelayMs: retryDelayMs,
      jitter: false,
    });
    const setTimeoutSpy = vi.spyOn(globalThis, "setTimeout");

    const download = downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", {
      signal: controller.signal,
    });
    // The client waits for its next attempt once it starts this timer.
    await vi.waitFor(() => {
      expect(setTimeoutSpy).toHaveBeenCalledWith(expect.any(Function), retryDelayMs);
    });
    controller.abort();

    await expect(download).rejects.toMatchObject({ status: 0 });
    expect(hits).toBe(1);
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(0);
  });

  it("removes its abort listener once the stream closes", async () => {
    server = await startTestServer((_req, res) => {
      res.writeHead(200);
      res.end("ok");
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
    const controller = new AbortController();

    const stream = await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", {
      signal: controller.signal,
    });
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(1);
    await readAll(stream);
    if (!stream.closed) {
      await once(stream, "close");
    }
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(0);
  });

  it("adds no abort listener when the stream is already closed", async () => {
    const stream = Readable.from([]);
    stream.destroy();
    await once(stream, "close");
    const http = {
      requestStream: async () => ({ stream, status: 200 }),
    } as unknown as HttpClient;
    const controller = new AbortController();

    await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json", {
      signal: controller.signal,
    });
    expect(getEventListeners(controller.signal, "abort")).toHaveLength(0);
  });

  it("fails the stream with a Node.js error when the connection drops, without a retry", async () => {
    let hits = 0;
    server = await startTestServer((_req, res) => {
      hits += 1;
      res.writeHead(200, { "Content-Length": "100" });
      res.write("first", () => res.socket?.destroy());
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    const stream = await downloadCodeTaskOutput(http, sandbox.id, "t_1", "result.json");
    const error = await readAll(stream).catch((e: unknown) => e);
    expect(error).toBeInstanceOf(Error);
    expect(error).not.toBeInstanceOf(SandboxServiceError);
    expect(hits).toBe(1);
  });

  it.each(["", "/abs", "a//b", "a/", "./a", "a/../b", "..", "a\\b", "a\0b", "x".repeat(1025)])(
    "rejects output path %j without a request",
    async (path) => {
      let requested = false;
      server = await startTestServer((_req, res) => {
        requested = true;
        res.writeHead(200);
        res.end();
      });
      const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

      await expect(downloadCodeTaskOutput(http, sandbox.id, "t_1", path)).rejects.toThrow(
        "Invalid output path",
      );
      expect(requested).toBe(false);
    },
  );

  it("rejects an invalid task ID without a request", async () => {
    let requested = false;
    server = await startTestServer((_req, res) => {
      requested = true;
      res.writeHead(200);
      res.end();
    });
    const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

    await expect(downloadCodeTaskOutput(http, sandbox.id, "..", "result.json")).rejects.toThrow(
      "Invalid task ID",
    );
    expect(requested).toBe(false);
  });
});

describe("deleteCodeTaskOutputs", () => {
  let server: TestServer | undefined;

  afterEach(async () => {
    await server?.close();
    server = undefined;
  });

  async function client(status: number): Promise<{ http: HttpClient; requests: string[] }> {
    const requests: string[] = [];
    server = await startTestServer((req, res) => {
      requests.push(`${req.method} ${req.url}`);
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(status === 204 ? undefined : JSON.stringify({ code: "x", message: "x" }));
    });
    return { http: new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 }), requests };
  }

  it("sends a DELETE for the task", async () => {
    const { http, requests } = await client(204);

    await expect(deleteCodeTaskOutputs(http, sandbox.id, "t_1")).resolves.toBeUndefined();
    expect(requests).toEqual([`DELETE /code/sandboxes/${sandbox.id}/tasks/t_1`]);
  });

  it("treats 404 as success", async () => {
    const { http } = await client(404);

    await expect(deleteCodeTaskOutputs(http, sandbox.id, "t_1")).resolves.toBeUndefined();
  });

  it("throws on other errors", async () => {
    const { http } = await client(500);

    await expect(deleteCodeTaskOutputs(http, sandbox.id, "t_1")).rejects.toMatchObject({
      status: 500,
    });
  });

  it.each(["", ".", "..", "not-a-uuid", `${sandbox.id}/..`])(
    "rejects sandbox ID %j without a request",
    async (sandboxId) => {
      const { http, requests } = await client(404);

      await expect(deleteCodeTaskOutputs(http, sandboxId, "t_1")).rejects.toThrow(
        "Invalid sandbox ID",
      );
      expect(requests).toEqual([]);
    },
  );

  it("rejects an invalid task ID without a request", async () => {
    const { http, requests } = await client(204);

    await expect(deleteCodeTaskOutputs(http, sandbox.id, "..")).rejects.toThrow("Invalid task ID");
    expect(requests).toEqual([]);
  });
});

describe("runCodeTask", () => {
  const id = "11111111-1111-4111-8111-111111111111";
  let server: TestServer | undefined;
  let requests: {
    method?: string;
    url?: string;
    headers: IncomingMessage["headers"];
    body: Buffer;
  }[] = [];

  afterEach(async () => {
    server?.server.closeAllConnections();
    await server?.close();
    server = undefined;
    requests = [];
  });

  /** Reads each request body, then hands the response to respond. */
  async function client(
    respond: (res: ServerResponse<IncomingMessage>, n: number) => void,
  ): Promise<HttpClient> {
    server = await startTestServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (chunk: Buffer) => chunks.push(chunk));
      req.on("end", () => {
        requests.push({
          method: req.method,
          url: req.url,
          headers: req.headers,
          body: Buffer.concat(chunks),
        });
        respond(res, requests.length);
      });
    });
    return new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
  }

  function events(res: ServerResponse<IncomingMessage>, lines: unknown[]): void {
    res.writeHead(200, { "Content-Type": "application/x-ndjson" });
    res.end(lines.map((line) => JSON.stringify(line) + "\n").join(""));
  }

  async function collect(iterable: AsyncIterable<unknown>): Promise<unknown[]> {
    const out: unknown[] = [];
    for await (const item of iterable) out.push(item);
    return out;
  }

  async function formData(request: (typeof requests)[number]): Promise<FormData> {
    return new Response(new Uint8Array(request.body), {
      headers: { "Content-Type": String(request.headers["content-type"]) },
    }).formData();
  }

  it("posts the spec and inputs as multipart and yields the events", async () => {
    const http = await client((res) =>
      events(res, [
        { type: "accepted", taskId: "t_1" },
        { type: "done", result: { ok: true } },
      ]),
    );

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: '{"code":"return 1"}',
      inputs: [
        { path: "bin/0", content: Buffer.from([0, 1, 2]) },
        { path: "bin/1", content: Readable.from([Buffer.from("str"), Buffer.from("eam")]) },
      ],
    });

    await expect(collect(stream)).resolves.toEqual([
      { type: "accepted", taskId: "t_1" },
      { type: "done", result: { ok: true } },
    ]);
    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({ method: "POST", url: `/code/sandboxes/${id}/tasks` });
    expect(requests[0].headers["x-api-key"]).toBe("key");

    const form = await formData(requests[0]);
    expect(JSON.parse(String(form.get("spec")))).toEqual({ taskId: "t_1", timeoutMs: 1000 });
    const inputs = form.getAll("input") as File[];
    expect(inputs.map((file) => file.name)).toEqual(["task.json", "bin/0", "bin/1"]);
    expect(await inputs[0].text()).toBe('{"code":"return 1"}');
    expect(inputs[0].type).toBe("application/json");
    expect([...new Uint8Array(await inputs[1].arrayBuffer())]).toEqual([0, 1, 2]);
    expect(await inputs[2].text()).toBe("stream");
  });

  it("sends a stream input as it is read", async () => {
    const input = new PassThrough();
    let received = "";
    server = await startTestServer((req, res) => {
      req.on("data", (chunk: Buffer) => {
        received += chunk.toString("utf-8");
        // The second write waits until the server has the first one.
        if (received.includes("first")) input.end("second");
      });
      req.on("end", () => events(res, [{ type: "done" }]));
    });
    const http = new HttpClient(server.baseUrl, "key");
    input.write("first");

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
      inputs: [{ path: "bin/0", content: input }],
    });

    await expect(collect(stream)).resolves.toEqual([{ type: "done" }]);
    expect(received).toContain("firstsecond");
  });

  it.each([429, 503])("does not retry a %i", async (status) => {
    const http = await client((res) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "sandbox is full", code: status, reason: "sandbox_full" }));
    });

    const err = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
    }).catch((e) => e);

    expect(err).toBeInstanceOf(SandboxServiceError);
    expect(err).toMatchObject({ status, reason: "sandbox_full" });
    expect(requests).toHaveLength(1);
  });

  it.each(["", "..", "not-a-uuid", `${id}/..`])(
    "rejects sandbox ID %j without a request and destroys the stream inputs",
    async (sandboxId) => {
      let requested = false;
      server = await startTestServer((_req, res) => {
        requested = true;
        res.writeHead(200);
        res.end();
      });
      const http = new HttpClient(server.baseUrl, "key");
      const input = new PassThrough();

      await expect(
        runCodeTask(http, sandboxId, {
          spec: { taskId: "t_1", timeoutMs: 1000 },
          taskInput: "{}",
          inputs: [{ path: "bin/0", content: input }],
        }),
      ).rejects.toThrow("Invalid sandbox ID");
      expect(input.destroyed).toBe(true);
      expect(requested).toBe(false);
    },
  );

  it("destroys the stream inputs of a refused task", async () => {
    server = await startTestServer((_req, res) => {
      res.writeHead(429, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "no free lane", code: 429, reason: "sandbox_full" }));
    });
    const http = new HttpClient(server.baseUrl, "key");
    // Never ends, as a slow upload would.
    const input = new PassThrough();
    input.write("x".repeat(1000));

    await expect(
      runCodeTask(http, id, {
        spec: { taskId: "t_1", timeoutMs: 1000 },
        taskInput: "{}",
        inputs: [{ path: "bin/0", content: input }],
      }),
    ).rejects.toMatchObject({
      status: 429,
      code: 429,
      reason: "sandbox_full",
      message: "no free lane",
    });
    expect(input.destroyed).toBe(true);
  });

  it("closes the connection when the iteration ends early", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    const http = await client((res) => {
      res.on("close", () => closed());
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write(JSON.stringify({ type: "accepted" }) + "\n");
    });

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
    });
    for await (const event of stream) {
      expect(event).toEqual({ type: "accepted" });
      break;
    }

    await responseClosed;
  });

  it("closes the connection on return() before the first event", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    const http = await client((res) => {
      res.on("close", () => closed());
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write(JSON.stringify({ type: "accepted" }) + "\n");
    });

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
    });
    await expect(stream.return()).resolves.toEqual({ done: true, value: undefined });

    await responseClosed;
  });

  it("fails the iteration and closes the connection when the signal aborts", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    const http = await client((res) => {
      res.on("close", () => closed());
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write(JSON.stringify({ type: "accepted" }) + "\n");
    });
    const controller = new AbortController();

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
      signal: controller.signal,
    });
    await stream.next();
    controller.abort();

    await expect(stream.next()).rejects.toMatchObject({ status: 0, message: "Request aborted" });
    await responseClosed;
  });

  it("yields no buffered event after the signal aborts", async () => {
    const http = await client((res) => {
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write('{"type":"accepted"}\n{"type":"heartbeat"}\n');
    });
    const controller = new AbortController();

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
      signal: controller.signal,
    });
    await expect(stream.next()).resolves.toEqual({ done: false, value: { type: "accepted" } });
    controller.abort();

    await expect(stream.next()).rejects.toMatchObject({ status: 0, message: "Request aborted" });
  });

  it.each([
    ["return()", (stream: AsyncGenerator<unknown>) => stream.return(undefined)],
    ["an abort", (_: AsyncGenerator<unknown>, controller: AbortController) => controller.abort()],
  ])("stops a pending upload on %s", async (_, close) => {
    // Answers at the first input chunk, while the upload is still open.
    server = await startTestServer((req, res) => {
      req.once("data", () => {
        res.writeHead(200, { "Content-Type": "application/x-ndjson" });
        res.write(JSON.stringify({ type: "accepted" }) + "\n");
      });
    });
    const http = new HttpClient(server.baseUrl, "key");
    const controller = new AbortController();
    // Never ends, as a slow upload would.
    const input = new PassThrough();
    input.write("x");

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
      inputs: [{ path: "bin/0", content: input }],
      signal: controller.signal,
    });
    await stream.next();
    await close(stream, controller);

    expect(input.destroyed).toBe(true);
  });

  it("ends a pending next() and closes the connection on return()", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    const http = await client((res) => {
      res.on("close", () => closed());
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write(JSON.stringify({ type: "accepted" }) + "\n");
    });

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
    });
    await stream.next();
    const pending = stream.next();

    await expect(stream.return()).resolves.toEqual({ done: true, value: undefined });
    await expect(pending).resolves.toEqual({ done: true, value: undefined });
    await responseClosed;
  });

  it("closes the connection and rethrows on throw()", async () => {
    let closed!: () => void;
    const responseClosed = new Promise<void>((resolve) => (closed = resolve));
    const http = await client((res) => {
      res.on("close", () => closed());
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write(JSON.stringify({ type: "accepted" }) + "\n");
    });

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
    });

    await expect(stream.throw(new Error("stop"))).rejects.toThrow("stop");
    await responseClosed;
  });

  it("fails the iteration when the connection drops", async () => {
    const http = await client((res) => {
      res.writeHead(200, { "Content-Type": "application/x-ndjson" });
      res.write(JSON.stringify({ type: "accepted" }) + "\n", () => res.socket?.destroy());
    });

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
    });

    await expect(stream.next()).resolves.toEqual({ done: false, value: { type: "accepted" } });
    await expect(stream.next()).rejects.toThrow();
  });

  it("fails the task when a waiting stream input fails", async () => {
    server = await startTestServer((req, res) => {
      req.resume();
      req.on("end", () => events(res, [{ type: "done" }]));
    });
    const http = new HttpClient(server.baseUrl, "key");
    // The encoder waits on the first input while the second one fails.
    const first = new PassThrough();
    first.write("x");
    const second = new PassThrough();

    const task = runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
      inputs: [
        { path: "bin/0", content: first },
        { path: "bin/1", content: second },
      ],
    });
    second.destroy(new Error("ENOENT"));

    await expect(task).rejects.toThrow("ENOENT");
    expect(first.destroyed).toBe(true);
  });

  it.each(["{", "[]", '{"taskId":"t_1"}', '{"type":"progress"}', "null"])(
    "throws InvalidStreamEventError for the line %s",
    async (line) => {
      const http = await client((res) => {
        res.writeHead(200, { "Content-Type": "application/x-ndjson" });
        res.end(line + "\n");
      });

      const stream = await runCodeTask(http, id, {
        spec: { taskId: "t_1", timeoutMs: 1000 },
        taskInput: "{}",
      });

      await expect(collect(stream)).rejects.toBeInstanceOf(InvalidStreamEventError);
    },
  );

  it("sends the content type of each input", async () => {
    const http = await client((res) => events(res, []));

    const stream = await runCodeTask(http, id, {
      spec: { taskId: "t_1", timeoutMs: 1000 },
      taskInput: "{}",
      inputs: [
        { path: "bin/0", content: "x", contentType: 'image/svg+xml; charset="utf-8"' },
        { path: "bin/1", content: "x" },
      ],
    });
    await collect(stream);

    const inputs = (await formData(requests[0])).getAll("input") as File[];
    expect(inputs.map((file) => file.type)).toEqual([
      "application/json",
      'image/svg+xml; charset="utf-8"',
      "application/octet-stream",
    ]);
  });

  it("refuses task.json in inputs and destroys the stream inputs", async () => {
    const http = await client((res) => events(res, []));
    const taskInput = new PassThrough();
    // The open fails after the destroy; unhandled, it would fail the run.
    const input = createReadStream(join(tmpdir(), `missing-${randomUUID()}`));

    await expect(
      runCodeTask(http, id, {
        spec: { taskId: "t_1", timeoutMs: 1000 },
        taskInput,
        inputs: [
          { path: "bin/0", content: input },
          { path: "task.json", content: "{}" },
        ],
      }),
    ).rejects.toThrow(/taskInput/);
    expect(taskInput.destroyed).toBe(true);
    expect(input.destroyed).toBe(true);
    await new Promise((resolve) => input.on("close", resolve));
    expect(requests).toHaveLength(0);
  });

  it("destroys the stream inputs when the spec cannot be serialized", async () => {
    const http = await client((res) => events(res, []));
    const taskInput = new PassThrough();
    const input = new PassThrough();

    await expect(
      runCodeTask(http, id, {
        spec: { taskId: "t_1", timeoutMs: 1000, limit: 1n },
        taskInput,
        inputs: [{ path: "bin/0", content: input }],
      }),
    ).rejects.toThrow(/BigInt/);
    expect(taskInput.destroyed).toBe(true);
    expect(input.destroyed).toBe(true);
    expect(requests).toHaveLength(0);
  });

  it("destroys the stream inputs when an input path is refused", async () => {
    const http = await client((res) => events(res, []));
    const input = new PassThrough();

    await expect(
      runCodeTask(http, id, {
        spec: { taskId: "t_1", timeoutMs: 1000 },
        taskInput: "{}",
        inputs: [
          { path: "bin/0", content: input },
          { path: 'a"b', content: "x" },
        ],
      }),
    ).rejects.toThrow(/must not contain/);
    expect(input.destroyed).toBe(true);
    expect(requests).toHaveLength(0);
  });
});
