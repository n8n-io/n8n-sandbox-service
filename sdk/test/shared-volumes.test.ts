import { createHash, randomUUID } from "node:crypto";
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterAll, afterEach, describe, expect, it } from "vitest";
import { SandboxClient } from "../src/client.js";
import { SandboxServiceError } from "../src/errors.js";
import { HttpClient } from "../src/http.js";
import { publishSharedVolume } from "../src/shared-volumes.js";
import type { RetryOptions, SharedVolumeWireResponse } from "../src/types.js";
import { startTestServer, type TestServer } from "./helpers.js";

const content = Buffer.from(`a tar ${randomUUID()}`);
const digest = `sha256:${createHash("sha256").update(content).digest("hex")}`;
const name = "code-runtime-n8n-js-2.42.0-arm64";
const wireVolume: SharedVolumeWireResponse = {
  digest,
  name,
  bytes: content.length,
  tar: { entries: 3, content_bytes: 10, decompressed_bytes: 2048 },
  published_at: 1763380000,
};
const volume = {
  digest,
  name,
  bytes: content.length,
  tar: { entries: 3, contentBytes: 10, decompressedBytes: 2048 },
  publishedAt: 1763380000,
};
const notFound = { status: 404, body: { error: "shared volume not found", code: 404 } };

type Answer = { status: number; body?: unknown; headers?: Record<string, string> };
type Received = {
  method?: string;
  url?: string;
  headers: NodeJS.Dict<string | string[]>;
  body: Buffer;
};

describe("shared volumes", () => {
  const dir = mkdtempSync(join(tmpdir(), "shared-volumes-"));
  const tarPath = join(dir, "volume.tar");
  writeFileSync(tarPath, content);

  let server: TestServer | undefined;
  let requests: Received[] = [];

  afterEach(async () => {
    await server?.close();
    server = undefined;
    requests = [];
  });

  afterAll(() => rmSync(dir, { recursive: true, force: true }));

  /** Answers the nth request (1-based) with answers[n - 1]. */
  async function client(...answers: Answer[]): Promise<HttpClient> {
    return setupHttp((attempt) => answers[attempt - 1]);
  }

  async function setupHttp(
    answer: (attempt: number, req: Received) => Answer,
    retry?: RetryOptions,
  ): Promise<HttpClient> {
    server = await startTestServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (chunk: Buffer) => chunks.push(chunk));
      req.on("end", () => {
        const received: Received = {
          method: req.method,
          url: req.url,
          headers: req.headers,
          body: Buffer.concat(chunks),
        };
        requests.push(received);
        const reply = answer(requests.length, received);
        res.writeHead(reply.status, {
          ...(reply.body !== undefined ? { "Content-Type": "application/json" } : {}),
          ...reply.headers,
        });
        res.end(reply.body !== undefined ? JSON.stringify(reply.body) : undefined);
      });
    });
    return new HttpClient(server.baseUrl, "key", { baseDelayMs: 0, ...retry });
  }

  describe("publishSharedVolume (tarPath)", () => {
    it("uploads the tar when the service does not have the digest", async () => {
      const http = await client(notFound, { status: 201, body: wireVolume });

      await expect(publishSharedVolume(http, { digest, name, tarPath })).resolves.toEqual({
        created: true,
        volume,
      });
      expect(requests.map(({ method, url }) => `${method} ${url}`)).toEqual([
        `GET /shared-volumes/${digest}`,
        `PUT /shared-volumes/${digest}?name=${name}`,
      ]);
      expect(requests[1].body.equals(content)).toBe(true);
      expect(requests[1].headers["content-length"]).toBe(String(content.length));
      expect(requests[1].headers["transfer-encoding"]).toBeUndefined();
    });

    it("does not upload when the service has the digest under the name", async () => {
      const http = await client({ status: 200, body: wireVolume });

      await expect(publishSharedVolume(http, { digest, name, tarPath })).resolves.toEqual({
        created: false,
        volume,
      });
      expect(requests).toHaveLength(1);
    });

    it("does not upload when the service has the digest and no name is asked", async () => {
      const http = await client({ status: 200, body: wireVolume });

      await expect(publishSharedVolume(http, { digest, tarPath })).resolves.toMatchObject({
        created: false,
      });
      expect(requests).toHaveLength(1);
    });

    it("sends the publish when the published volume has no name, so that it gets the name", async () => {
      const { name: _name, ...unnamed } = wireVolume;
      const http = await client({ status: 200, body: unnamed }, { status: 200, body: wireVolume });

      await expect(publishSharedVolume(http, { digest, name, tarPath })).resolves.toEqual({
        created: false,
        volume,
      });
      expect(requests[1].method).toBe("PUT");
    });

    it("fails without an upload when the published volume has another name", async () => {
      const nameMismatch = {
        status: 409,
        body: { error: "another name", code: 409, reason: "name_mismatch" },
      };
      const http = await client({ status: 200, body: wireVolume }, nameMismatch);

      await expect(
        publishSharedVolume(http, { digest, name: "another-name", tarPath }),
      ).rejects.toMatchObject({ status: 409, code: 409, reason: "name_mismatch" });
      expect(requests).toHaveLength(1);
    });

    it("publishes without a name", async () => {
      const http = await client(notFound, { status: 201, body: wireVolume });

      await publishSharedVolume(http, { digest, tarPath });

      expect(requests[1].url).toBe(`/shared-volumes/${digest}`);
    });

    it("maps the image of the volume", async () => {
      const image = { bytes: 4096, digest: `sha256:${"b".repeat(64)}` };
      const http = await client({ status: 200, body: { ...wireVolume, image } });

      const published = await publishSharedVolume(http, { digest, name, tarPath });

      expect(published.volume.image).toEqual(image);
    });

    it("fails with the reason of the service", async () => {
      const http = await client(notFound, {
        status: 409,
        body: { error: "name is taken", code: 409, reason: "name_taken" },
      });

      await expect(publishSharedVolume(http, { digest, name, tarPath })).rejects.toMatchObject({
        status: 409,
        reason: "name_taken",
      });
    });

    it("fails without an upload when there is no volume store", async () => {
      const http = await client({
        status: 501,
        body: { error: "no volume store", code: 501, reason: "volume_store_disabled" },
      });

      await expect(publishSharedVolume(http, { digest, name, tarPath })).rejects.toMatchObject({
        status: 501,
        reason: "volume_store_disabled",
      });
      expect(requests).toHaveLength(1);
    });

    it("sends the whole tar again when the service asks to retry", async () => {
      const http = await client(
        notFound,
        { status: 503, body: { error: "interrupted", code: 503, reason: "publish_interrupted" } },
        { status: 201, body: wireVolume },
      );

      await expect(publishSharedVolume(http, { digest, name, tarPath })).resolves.toMatchObject({
        created: true,
      });
      expect(requests[2].body.equals(content)).toBe(true);
    });

    it("refuses a digest that is not a sha256 digest, before any request", async () => {
      const http = await client();

      await expect(publishSharedVolume(http, { digest: "sha256:..", tarPath })).rejects.toThrow(
        "Invalid digest",
      );
      expect(requests).toHaveLength(0);
    });

    it("fails without an upload when the tar file is missing", async () => {
      const http = await client(notFound);

      await expect(
        publishSharedVolume(http, { digest, tarPath: join(dir, "missing.tar") }),
      ).rejects.toMatchObject({ code: "ENOENT" });
      expect(requests).toHaveLength(1);
    });

    // The root user can read a file of mode 000.
    it.skipIf(process.getuid?.() === 0)(
      "fails once with the file system error when the tar file is not readable",
      async () => {
        const unreadableTarPath = join(dir, "unreadable.tar");
        writeFileSync(unreadableTarPath, content);
        chmodSync(unreadableTarPath, 0o000);
        const http = await client(notFound);

        await expect(
          publishSharedVolume(http, { digest, tarPath: unreadableTarPath }),
        ).rejects.toMatchObject({ code: "EACCES" });
        expect(requests).toHaveLength(1);
      },
    );

    it("stops when the signal is aborted", async () => {
      const http = await client(notFound);
      const abort = new AbortController();
      abort.abort();

      await expect(
        publishSharedVolume(http, { digest, tarPath, signal: abort.signal }),
      ).rejects.toBeInstanceOf(SandboxServiceError);
      expect(requests).toHaveLength(0);
    });

    it("stops an upload in progress when the signal is aborted", async () => {
      const abort = new AbortController();
      const methods: Array<string | undefined> = [];
      server = await startTestServer((req, res) => {
        methods.push(req.method);
        if (req.method === "GET") {
          res.writeHead(notFound.status, { "Content-Type": "application/json" });
          res.end(JSON.stringify(notFound.body));
        } else {
          // The upload gets no response.
          abort.abort();
        }
      });
      const http = new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });

      await expect(
        publishSharedVolume(http, { digest, tarPath, signal: abort.signal }),
      ).rejects.toMatchObject({ status: 0 });
      expect(methods).toEqual(["GET", "PUT"]);
      server.server.closeAllConnections();
    });
  });

  describe("publishSharedVolume (body & retries)", () => {
    it("computes digest from body, sends Content-Length, and handles Uint8Array slices", async () => {
      const http = await client(notFound, { status: 201, body: wireVolume }, notFound, {
        status: 200,
        body: wireVolume,
      });

      const createdResult = await publishSharedVolume(http, { body: content, name });
      expect(createdResult).toEqual({ created: true, volume });
      expect(requests[1].method).toBe("PUT");
      expect(requests[1].url).toBe(`/shared-volumes/${digest}?name=${name}`);
      expect(requests[1].headers["content-length"]).toBe(String(content.byteLength));
      expect(requests[1].headers["transfer-encoding"]).toBeUndefined();
      expect(requests[1].body.equals(content)).toBe(true);

      // Slice into a larger buffer to verify byteOffset/byteLength handling on Uint8Array.
      const padded = Buffer.concat([Buffer.from("xxxx"), content, Buffer.from("yyyy")]);
      const slice = new Uint8Array(padded.buffer, padded.byteOffset + 4, content.byteLength);

      const existingResult = await publishSharedVolume(http, { body: slice, digest });
      expect(existingResult.created).toBe(false);
      expect(requests[3].url).toBe(`/shared-volumes/${digest}`);
      expect(requests[3].body.equals(content)).toBe(true);
    });

    it("rejects before sending when provided digest does not match body", async () => {
      const http = await client();
      const wrongDigest = `sha256:${"0".repeat(64)}`;

      await expect(
        publishSharedVolume(http, { body: content, digest: wrongDigest }),
      ).rejects.toThrow("digest mismatch");
      expect(requests).toHaveLength(0);
    });

    it.each([
      {
        label: "409 publish_in_progress",
        status: 409,
        body: { error: "publish in progress", reason: "publish_in_progress" },
        headers: { "Retry-After": "0" },
      },
      {
        label: "429 publish_limit",
        status: 429,
        body: { error: "too many publishes", reason: "publish_limit" },
        headers: { "Retry-After": "0" },
      },
      {
        label: "503 no_capacity",
        status: 503,
        body: { error: "no runner took build", reason: "no_capacity" },
        headers: { "Retry-After": "0" },
      },
      {
        label: "503 publish_interrupted",
        status: 503,
        body: { error: "publish interrupted", reason: "publish_interrupted" },
        headers: undefined,
      },
    ])("retries upload on $label and succeeds", async ({ status, body, headers }) => {
      const http = await client(
        notFound,
        { status, body, headers },
        { status: 200, body: wireVolume },
      );

      const result = await publishSharedVolume(http, { body: content });
      expect(result.created).toBe(false);
      expect(requests.map((req) => req.method)).toEqual(["GET", "PUT", "PUT"]);
    });

    it("honours Retry-After and stops waiting when aborted", async () => {
      const http = await setupHttp(
        (_attempt, req) =>
          req.method === "GET"
            ? notFound
            : {
                status: 409,
                body: { error: "publish in progress", reason: "publish_in_progress" },
                headers: { "Retry-After": "30" },
              },
        { attempts: 3, baseDelayMs: 0 },
      );

      const controller = new AbortController();
      setTimeout(() => controller.abort(), 30);

      const startedAt = Date.now();
      await expect(
        publishSharedVolume(http, { body: content, signal: controller.signal }),
      ).rejects.toThrow("Request aborted");
      // Proves Retry-After prevented an immediate retry at baseDelayMs: 0, and abort cut it short.
      expect(Date.now() - startedAt).toBeLessThan(5_000);
      expect(requests.map((req) => req.method)).toEqual(["GET", "PUT"]);
    });

    it("stops retrying after configured attempts and preserves error reason", async () => {
      const http = await setupHttp(
        (_attempt, req) =>
          req.method === "GET"
            ? notFound
            : {
                status: 409,
                body: { error: "publish in progress", reason: "publish_in_progress" },
                headers: { "Retry-After": "0" },
              },
        { attempts: 2 },
      );

      await expect(publishSharedVolume(http, { body: content })).rejects.toMatchObject({
        status: 409,
        reason: "publish_in_progress",
      });
      expect(requests.map((req) => req.method)).toEqual(["GET", "PUT", "PUT", "PUT"]);
    });

    it.each([
      { status: 403, body: { error: "forbidden" }, expectedReason: undefined },
      {
        status: 409,
        body: { error: "name taken", reason: "name_taken" },
        expectedReason: "name_taken",
      },
      {
        status: 409,
        body: { error: "name mismatch", reason: "name_mismatch" },
        expectedReason: "name_mismatch",
      },
      {
        status: 413,
        body: { error: "too large", reason: "too_large" },
        expectedReason: "too_large",
      },
      {
        status: 422,
        body: { error: "invalid tar", reason: "invalid_tar" },
        expectedReason: "invalid_tar",
      },
      {
        status: 501,
        body: { error: "volume store disabled", reason: "volume_store_disabled" },
        expectedReason: "volume_store_disabled",
      },
      {
        status: 503,
        body: { error: "other unavailable" },
        expectedReason: undefined,
      },
    ])(
      "does not retry upload on $status ($expectedReason) and preserves reason",
      async ({ status, body, expectedReason }) => {
        const http = await setupHttp(
          (_attempt, req) => (req.method === "GET" ? notFound : { status, body }),
          { attempts: 3 },
        );

        try {
          await publishSharedVolume(http, { body: content });
          throw new Error("Expected publishSharedVolume to throw");
        } catch (error) {
          expect(error).toBeInstanceOf(SandboxServiceError);
          expect(error).toMatchObject({ status, reason: expectedReason });
        }
        expect(requests.map((req) => req.method)).toEqual(["GET", "PUT"]);
      },
    );
  });

  describe("getSharedVolume, listSharedVolumes, deleteSharedVolume", () => {
    it("gets, lists (with and without name) and deletes shared volumes", async () => {
      const { name: _name, ...unnamedWire } = wireVolume;
      let deleteCalls = 0;

      await setupHttp((_attempt, req) => {
        if (req.method === "GET" && req.url === `/shared-volumes/${digest}`) {
          return { status: 200, body: unnamedWire };
        }
        if (req.method === "GET" && req.url === "/shared-volumes") {
          return { status: 200, body: [wireVolume, unnamedWire] };
        }
        if (req.method === "GET" && req.url === `/shared-volumes?name=${name}`) {
          return { status: 200, body: [wireVolume] };
        }
        if (req.method === "DELETE" && req.url === `/shared-volumes/${digest}`) {
          deleteCalls += 1;
          return deleteCalls === 1 ? { status: 204 } : notFound;
        }
        return { status: 500, body: { error: "unexpected" } };
      });

      const sdkClient = new SandboxClient({
        baseUrl: server!.baseUrl,
        apiKey: "publisher-key",
        retry: { baseDelayMs: 0 },
      });

      const fetched = await sdkClient.getSharedVolume(digest);
      expect(fetched).toEqual({
        digest,
        bytes: content.length,
        tar: { entries: 3, contentBytes: 10, decompressedBytes: 2048 },
        publishedAt: 1763380000,
      });

      const all = await sdkClient.listSharedVolumes();
      expect(all).toHaveLength(2);

      const byName = await sdkClient.listSharedVolumes({ name });
      expect(byName).toHaveLength(1);
      expect(byName[0].name).toBe(name);

      await sdkClient.deleteSharedVolume(digest);
      // 404 is treated as success.
      await sdkClient.deleteSharedVolume(digest);
      expect(deleteCalls).toBe(2);
    });

    it("stops a listSharedVolumes request in progress and its retries when the signal is aborted", async () => {
      const abort = new AbortController();
      let lookups = 0;
      server = await startTestServer(() => {
        lookups += 1;
        // The lookup gets no response.
        abort.abort();
      });
      const sdkClient = new SandboxClient({
        baseUrl: server.baseUrl,
        apiKey: "key",
        retry: { attempts: 3, baseDelayMs: 0 },
      });

      await expect(
        sdkClient.listSharedVolumes({ name, signal: abort.signal }),
      ).rejects.toMatchObject({ status: 0 });
      expect(lookups).toBe(1);
      server.server.closeAllConnections();
    });

    it("rejects malformed digests on getSharedVolume and deleteSharedVolume", async () => {
      await setupHttp(() => ({ status: 200, body: wireVolume }));
      const sdkClient = new SandboxClient({ baseUrl: server!.baseUrl, apiKey: "publisher-key" });

      await expect(sdkClient.getSharedVolume("../sandboxes")).rejects.toThrow("Invalid digest");
      await expect(sdkClient.deleteSharedVolume("sha256:short")).rejects.toThrow("Invalid digest");
      expect(requests).toHaveLength(0);
    });
  });
});
