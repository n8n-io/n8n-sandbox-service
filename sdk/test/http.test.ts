import { createServer, type AddressInfo } from "node:net";
import { PassThrough, Readable } from "node:stream";
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { RequestTimeoutError, SandboxServiceError } from "../src/errors.js";
import { HttpClient } from "../src/http.js";
import { startTestServer, type TestServer } from "./helpers.js";

describe("HttpClient", () => {
  let server: TestServer;
  let baseUrl: string;

  beforeAll(async () => {
    server = await startTestServer((req, res) => {
      if (req.url === "/stream-error") {
        res.writeHead(404, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "sandbox not found", code: 4041 }));
        return;
      }

      if (req.url === "/buffer-error") {
        res.writeHead(404, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "file not found", code: 4042 }));
        return;
      }

      res.writeHead(500, { "Content-Type": "text/plain" });
      res.end("unexpected request");
    });
    baseUrl = server.baseUrl;
  });

  afterAll(async () => {
    await server.close();
  });

  it("preserves JSON error payloads for stream requests", async () => {
    const client = new HttpClient(baseUrl);

    try {
      await client.requestStream("POST", "/stream-error");
      throw new Error("Expected requestStream to throw");
    } catch (error) {
      expect(error).toBeInstanceOf(SandboxServiceError);
      expect(error).toMatchObject({
        message: "sandbox not found",
        status: 404,
        code: 4041,
      });
    }
  });

  it("reads at most 64 KiB of a streamed error body", async () => {
    // Sends an error body that never ends, until the client closes the connection.
    const endless = await startTestServer((_req, res) => {
      res.writeHead(500, { "Content-Type": "text/plain" });
      const chunk = "x".repeat(16 * 1024);
      const write = () => {
        let hasRoom = true;
        while (hasRoom) {
          hasRoom = res.write(chunk);
        }
      };
      res.on("drain", write);
      write();
    });
    try {
      const client = new HttpClient(endless.baseUrl, "key", { attempts: 0 });

      const error = await client.requestStream("GET", "/").catch((e: unknown) => e);
      expect(error).toBeInstanceOf(SandboxServiceError);
      expect((error as SandboxServiceError).status).toBe(500);
      expect((error as SandboxServiceError).message.length).toBeLessThanOrEqual(64 * 1024);
    } finally {
      endless.server.closeAllConnections();
      await endless.close();
    }
  });

  it("preserves JSON error payloads for buffer requests", async () => {
    const client = new HttpClient(baseUrl);

    try {
      await client.requestBuffer("GET", "/buffer-error");
      throw new Error("Expected requestBuffer to throw");
    } catch (error) {
      expect(error).toBeInstanceOf(SandboxServiceError);
      expect(error).toMatchObject({
        message: "file not found",
        status: 404,
        code: 4042,
      });
    }
  });

  it("does not retry 502 responses with default retry options", async () => {
    let hits = 0;
    const failServer = await startTestServer((req, res) => {
      if (req.url !== "/always-502") {
        res.writeHead(404);
        res.end();
        return;
      }
      hits += 1;
      res.writeHead(502, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "sandbox not running" }));
    });

    try {
      const client = new HttpClient(failServer.baseUrl);
      await expect(client.requestJson("GET", "/always-502")).rejects.toMatchObject({
        status: 502,
        message: "sandbox not running",
      });
      expect(hits).toBe(1);
    } finally {
      await failServer.close();
    }
  });

  it("retries transient 503 responses and eventually succeeds", async () => {
    let hits = 0;
    const retryServer = await startTestServer((req, res) => {
      if (req.url !== "/retry-503") {
        res.writeHead(404);
        res.end();
        return;
      }
      hits += 1;
      if (hits < 3) {
        res.writeHead(503, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "sandbox unavailable" }));
        return;
      }
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
    });

    try {
      const client = new HttpClient(retryServer.baseUrl, undefined, {
        attempts: 3,
        baseDelayMs: 1,
        maxDelayMs: 2,
        jitter: false,
      });
      const out = await client.requestJson<{ ok: boolean }>("GET", "/retry-503");
      expect(out).toEqual({ ok: true });
      expect(hits).toBe(3);
    } finally {
      await retryServer.close();
    }
  });

  it("retries 503 with default retry options when none passed", async () => {
    let hits = 0;
    const retryServer = await startTestServer((req, res) => {
      if (req.url !== "/default-retry") {
        res.writeHead(404);
        res.end();
        return;
      }
      hits += 1;
      if (hits < 4) {
        res.writeHead(503, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "runner unavailable" }));
        return;
      }
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
    });

    try {
      const client = new HttpClient(retryServer.baseUrl, undefined, {
        baseDelayMs: 1,
        maxDelayMs: 2,
        jitter: false,
      });
      const out = await client.requestJson<{ ok: boolean }>("GET", "/default-retry");
      expect(out).toEqual({ ok: true });
      expect(hits).toBe(4);
    } finally {
      await retryServer.close();
    }
  });

  it("stops after retry budget on transient failures", async () => {
    let hits = 0;
    const failServer = await startTestServer((req, res) => {
      if (req.url !== "/always-503") {
        res.writeHead(404);
        res.end();
        return;
      }
      hits += 1;
      res.writeHead(503, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "sandbox unavailable" }));
    });

    try {
      const client = new HttpClient(failServer.baseUrl, undefined, {
        attempts: 2,
        baseDelayMs: 1,
        maxDelayMs: 2,
        jitter: false,
      });
      await expect(client.requestJson("GET", "/always-503")).rejects.toMatchObject({
        status: 503,
        message: "sandbox unavailable",
      });
      // initial + 2 retries
      expect(hits).toBe(3);
    } finally {
      await failServer.close();
    }
  });

  it("does not retry non-idempotent POST by default", async () => {
    let hits = 0;
    const postServer = await startTestServer((req, res) => {
      if (req.url !== "/post-503") {
        res.writeHead(404);
        res.end();
        return;
      }
      hits += 1;
      res.writeHead(503, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "sandbox unavailable" }));
    });

    try {
      const client = new HttpClient(postServer.baseUrl, undefined, {
        attempts: 3,
        baseDelayMs: 1,
        maxDelayMs: 2,
        jitter: false,
      });
      await expect(
        client.requestJson("POST", "/post-503", { data: { x: 1 } }),
      ).rejects.toMatchObject({
        status: 503,
      });
      expect(hits).toBe(1);
    } finally {
      await postServer.close();
    }
  });

  it("retries non-idempotent POST only when explicitly opted in", async () => {
    let hits = 0;
    const postServer = await startTestServer((req, res) => {
      if (req.url !== "/post-retry") {
        res.writeHead(404);
        res.end();
        return;
      }
      hits += 1;
      if (hits < 3) {
        res.writeHead(503, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "sandbox unavailable" }));
        return;
      }
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
    });

    try {
      const client = new HttpClient(postServer.baseUrl, undefined, {
        attempts: 3,
        baseDelayMs: 1,
        maxDelayMs: 2,
        jitter: false,
      });
      const out = await client.requestJson<{ ok: boolean }>("POST", "/post-retry", {
        data: { x: 1 },
        retry: "always",
      });
      expect(out).toEqual({ ok: true });
      expect(hits).toBe(3);
    } finally {
      await postServer.close();
    }
  });

  it("retries a 429", async () => {
    let hits = 0;
    const limitedServer = await startTestServer((req, res) => {
      hits += 1;
      if (hits === 1) {
        res.writeHead(429, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "too many requests in progress for this sandbox" }));
        return;
      }
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
    });

    try {
      const client = new HttpClient(limitedServer.baseUrl, undefined, { baseDelayMs: 1 });
      const out = await client.requestJson<{ ok: boolean }>("GET", "/limited");
      expect(out).toEqual({ ok: true });
      expect(hits).toBe(2);
    } finally {
      await limitedServer.close();
    }
  });

  describe("a 429 on a non-idempotent POST", () => {
    let hits = 0;
    let limitedServer: TestServer;

    beforeAll(async () => {
      limitedServer = await startTestServer((_req, res) => {
        hits += 1;
        res.writeHead(429, { "Content-Type": "application/json", "Retry-After": "1" });
        res.end(JSON.stringify({ error: "too many requests in progress for this sandbox" }));
      });
    });

    afterAll(async () => {
      await limitedServer.close();
    });

    it("is retried, since the request limits refuse it before it reaches the sandbox", async () => {
      hits = 0;
      const client = new HttpClient(limitedServer.baseUrl, undefined, {
        attempts: 2,
        baseDelayMs: 1,
        jitter: false,
      });
      await expect(client.requestVoid("POST", "/mkdir")).rejects.toMatchObject({ status: 429 });
      expect(hits).toBe(3);
    });

    it("is not retried when 429 is left out of retryOnStatuses", async () => {
      hits = 0;
      const client = new HttpClient(limitedServer.baseUrl, undefined, {
        baseDelayMs: 1,
        retryOnStatuses: [503],
      });
      await expect(client.requestVoid("POST", "/mkdir")).rejects.toMatchObject({ status: 429 });
      expect(hits).toBe(1);
    });

    it("stops waiting to retry when aborted", async () => {
      hits = 0;
      const client = new HttpClient(limitedServer.baseUrl, undefined, { baseDelayMs: 60_000 });
      const controller = new AbortController();
      const started = Date.now();
      const request = client.requestVoid("POST", "/mkdir", { signal: controller.signal });
      setTimeout(() => controller.abort(), 20);

      await expect(request).rejects.toThrow("Request aborted");
      expect(Date.now() - started).toBeLessThan(5_000);
      expect(hits).toBe(1);
    });
  });

  describe("retryDelayFor", () => {
    const client = new HttpClient("http://localhost", undefined, {
      attempts: 3,
      baseDelayMs: 10,
      maxDelayMs: 1000,
      jitter: false,
    });

    it("backs off exponentially", () => {
      const error = new SandboxServiceError("limited", 429);
      expect(client.retryDelayFor(error, 0)).toBe(10);
      expect(client.retryDelayFor(error, 2)).toBe(40);
    });

    it("stops for statuses outside retryOnStatuses and after the last attempt", () => {
      expect(client.retryDelayFor(new SandboxServiceError("bad", 400), 0)).toBeUndefined();
      expect(client.retryDelayFor(new SandboxServiceError("limited", 429), 3)).toBeUndefined();
    });

    it("keeps jitter within maxDelayMs", () => {
      const jittery = new HttpClient("http://localhost", undefined, {
        attempts: 3,
        baseDelayMs: 10_000,
        maxDelayMs: 1000,
        jitter: true,
      });
      const random = vi.spyOn(Math, "random").mockReturnValue(0.99);
      try {
        expect(jittery.retryDelayFor(new SandboxServiceError("limited", 429), 0)).toBe(1000);
      } finally {
        random.mockRestore();
      }
    });
  });

  describe("request timeout", () => {
    let hits = 0;
    let stalledServer: TestServer;

    beforeAll(async () => {
      stalledServer = await startTestServer((req, res) => {
        hits += 1;
        if (req.url === "/stalled-body") {
          res.writeHead(200, { "Content-Type": "application/json" });
          res.write('{"ok":');
          return;
        }
        if (req.url === "/slow-stream") {
          res.writeHead(200, { "Content-Type": "text/plain" });
          setTimeout(() => res.end("late"), 100);
          return;
        }
        if (req.url === "/slow") {
          setTimeout(() => {
            res.writeHead(200, { "Content-Type": "application/json" });
            res.end(JSON.stringify({ ok: true }));
          }, 100);
        }
        // Any other request gets no response.
      });
    });

    afterAll(async () => {
      stalledServer.server.closeAllConnections();
      await stalledServer.close();
    });

    const stalledClient = (requestTimeoutMs: number, attempts = 0) =>
      new HttpClient(
        stalledServer.baseUrl,
        undefined,
        { attempts, baseDelayMs: 0 },
        requestTimeoutMs,
      );

    it.each([
      ["requestJson", (client: HttpClient) => client.requestJson("POST", "/no-response")],
      ["requestVoid", (client: HttpClient) => client.requestVoid("POST", "/no-response")],
      ["requestBuffer", (client: HttpClient) => client.requestBuffer("GET", "/no-response")],
    ])("fails a %s that gets no response", async (_name, send) => {
      const request = send(stalledClient(30));

      await expect(request).rejects.toBeInstanceOf(RequestTimeoutError);
      await expect(request).rejects.toMatchObject({
        message: "Sandbox service request timed out",
        status: 0,
        timeoutMs: 30,
      });
    });

    it("fails a request whose response body does not end", async () => {
      await expect(stalledClient(30).requestJson("GET", "/stalled-body")).rejects.toBeInstanceOf(
        RequestTimeoutError,
      );
    });

    it("applies to each attempt, and a timeout is retried like a transport error", async () => {
      hits = 0;
      await expect(
        stalledClient(30, 2).requestVoid("DELETE", "/no-response"),
      ).rejects.toBeInstanceOf(RequestTimeoutError);
      expect(hits).toBe(3);
    });

    it("does not retry a timeout of a non-idempotent POST", async () => {
      hits = 0;
      await expect(stalledClient(30, 2).requestVoid("POST", "/no-response")).rejects.toBeInstanceOf(
        RequestTimeoutError,
      );
      expect(hits).toBe(1);
    });

    it("reports an abort by the caller as an abort, without a retry", async () => {
      hits = 0;
      const controller = new AbortController();
      const request = stalledClient(60_000, 2).requestVoid("DELETE", "/no-response", {
        signal: controller.signal,
      });
      await vi.waitFor(() => expect(hits).toBe(1));
      controller.abort();

      const error: unknown = await request.catch((caught: unknown) => caught);
      expect(error).toBeInstanceOf(SandboxServiceError);
      expect(error).not.toBeInstanceOf(RequestTimeoutError);
      expect(error).toMatchObject({ status: 0 });
      expect(hits).toBe(1);
    });

    it("does not limit a stream response", async () => {
      const { stream } = await stalledClient(30).requestStream("GET", "/slow-stream");
      const chunks: Buffer[] = [];
      for await (const chunk of stream) chunks.push(chunk as Buffer);

      expect(Buffer.concat(chunks).toString()).toBe("late");
    });

    it("sets no limit on a request that opts out", async () => {
      await expect(
        stalledClient(30).requestJson("GET", "/slow", { withoutRequestTimeout: true }),
      ).resolves.toEqual({ ok: true });
    });

    it("sets no limit when requestTimeoutMs is 0", async () => {
      await expect(stalledClient(0).requestJson("GET", "/slow")).resolves.toEqual({ ok: true });
    });

    it.each([-1, 1.5, Number.NaN, Number.POSITIVE_INFINITY, 2_147_483_648])(
      "refuses requestTimeoutMs %s",
      (requestTimeoutMs) => {
        expect(
          () => new HttpClient("http://localhost", undefined, undefined, requestTimeoutMs),
        ).toThrow("requestTimeoutMs must be an integer from 0 to 2147483647");
      },
    );
  });

  it("never follows a redirect, so the API key never reaches another origin", async () => {
    let targetHits = 0;
    const target = await startTestServer((_req, res) => {
      targetHits += 1;
      res.writeHead(200);
      res.end();
    });
    const redirecting = await startTestServer((_req, res) => {
      res.writeHead(302, { Location: `${target.baseUrl}/steal` });
      res.end();
    });

    try {
      const client = new HttpClient(redirecting.baseUrl, "secret-key", { attempts: 0 });
      const calls = [
        client.requestJson("GET", "/redirect"),
        client.requestStream("GET", "/redirect"),
        client.requestBuffer("GET", "/redirect"),
      ];
      for (const call of calls) {
        await expect(call).rejects.toMatchObject({ name: "SandboxServiceError", status: 302 });
      }
      expect(targetHits).toBe(0);
    } finally {
      await redirecting.close();
      await target.close();
    }
  });

  describe("uploadStream", () => {
    const content = Buffer.alloc(8 * 1024 * 1024, 1);
    let uploadServer: TestServer | undefined;

    afterEach(async () => {
      uploadServer?.server.closeAllConnections();
      await uploadServer?.close();
      uploadServer = undefined;
    });

    async function uploadClient(
      handler: Parameters<typeof startTestServer>[0],
      requestTimeoutMs?: number,
    ): Promise<HttpClient> {
      uploadServer = await startTestServer(handler);
      return new HttpClient(uploadServer.baseUrl, undefined, { baseDelayMs: 0 }, requestTimeoutMs);
    }

    it("does not open the body when the signal is aborted", async () => {
      const client = await uploadClient((_req, res) => res.end());
      const openBody = vi.fn(() => Readable.from([content]));
      const abort = new AbortController();
      abort.abort();

      await expect(
        client.uploadStream("PUT", "/upload", openBody, { signal: abort.signal }),
      ).rejects.toMatchObject({ status: 0 });
      expect(openBody).not.toHaveBeenCalled();
    });

    it("ignores an error of the body after the attempt ends", async () => {
      const client = await uploadClient((_req, res) => res.end());
      const body = new PassThrough();
      const abort = new AbortController();
      const openBody = () => {
        abort.abort();
        return body;
      };

      await expect(
        client.uploadStream("PUT", "/upload", openBody, { signal: abort.signal }),
      ).rejects.toBeInstanceOf(SandboxServiceError);
      expect(body.destroyed).toBe(true);
      // Without a listener, this error would be unhandled and fail the run.
      body.emit("error", new Error("late"));
    });

    it("gives each attempt a new body and destroys it", async () => {
      const received: number[] = [];
      const client = await uploadClient((req, res) => {
        let bytes = 0;
        req.on("data", (chunk: Buffer) => {
          bytes += chunk.length;
        });
        req.on("end", () => {
          received.push(bytes);
          res.writeHead(received.length === 1 ? 503 : 201, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ ok: true }));
        });
      });
      const bodies: Readable[] = [];
      const openBody = () => {
        bodies.push(Readable.from([content]));
        return bodies[bodies.length - 1];
      };

      await expect(client.uploadStream("PUT", "/upload", openBody)).resolves.toEqual({
        data: { ok: true },
        status: 201,
      });
      expect(received).toEqual([content.length, content.length]);
      expect(bodies.map((body) => body.destroyed)).toEqual([true, true]);
    });

    it("fails with an answer that the service sends before it reads the body", async () => {
      const refusal = JSON.stringify({ error: "name is taken", code: 409, reason: "name_taken" });
      let connections = 0;
      // Like the service, it answers, does not read the body, and closes 500 ms later.
      const early = createServer((socket) => {
        connections += 1;
        socket.on("error", () => {});
        socket.once("data", () => {
          socket.pause();
          socket.end(
            "HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nConnection: close\r\n" +
              `Content-Length: ${refusal.length}\r\n\r\n${refusal}`,
          );
          setTimeout(() => socket.resetAndDestroy(), 500);
        });
      });
      await new Promise<void>((resolve) => early.listen(0, "127.0.0.1", resolve));
      const { port } = early.address() as AddressInfo;
      const client = new HttpClient(`http://127.0.0.1:${port}`, undefined, { baseDelayMs: 0 });
      const bodies: Readable[] = [];
      const openBody = () => {
        bodies.push(Readable.from([content, content, content, content]));
        return bodies[bodies.length - 1];
      };

      try {
        await expect(
          client.uploadStream("PUT", "/upload", openBody, {
            headers: { "Content-Length": String(4 * content.length) },
          }),
        ).rejects.toMatchObject({ status: 409, reason: "name_taken" });
        expect(connections).toBe(1);
        expect(bodies.map((body) => body.destroyed)).toEqual([true]);
      } finally {
        await new Promise((resolve) => early.close(resolve));
      }
    });

    it("destroys the body when the signal is aborted during the upload", async () => {
      const abort = new AbortController();
      // The request gets no response.
      const client = await uploadClient(() => abort.abort());
      const body = new PassThrough();
      body.write(content);

      await expect(
        client.uploadStream("PUT", "/upload", () => body, { signal: abort.signal }),
      ).rejects.toMatchObject({ status: 0 });
      expect(body.destroyed).toBe(true);
    });

    it("does not apply the request timeout to the upload", async () => {
      const requestTimeoutMs = 20;
      const client = await uploadClient((req, res) => {
        req.resume();
        req.on("end", () => {
          setTimeout(() => {
            res.writeHead(201, { "Content-Type": "application/json" });
            res.end(JSON.stringify({ ok: true }));
          }, 5 * requestTimeoutMs);
        });
      }, requestTimeoutMs);

      await expect(
        client.uploadStream("PUT", "/upload", () => Readable.from([content])),
      ).resolves.toEqual({ data: { ok: true }, status: 201 });
    });
  });
});
