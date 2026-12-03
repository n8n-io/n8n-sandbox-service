import { createHash } from "node:crypto";
import { afterEach, describe, expect, it } from "vitest";
import { SandboxClient } from "../src/client.js";
import { SandboxServiceError } from "../src/errors.js";
import type { RetryOptions, SharedVolumeWire } from "../src/types.js";
import { startTestServer, type TestServer } from "./helpers.js";

const SAMPLE_BODY = Buffer.from("fake-tar-bytes");
const SAMPLE_DIGEST = `sha256:${createHash("sha256").update(SAMPLE_BODY).digest("hex")}`;

const SAMPLE_WIRE: SharedVolumeWire = {
  digest: SAMPLE_DIGEST,
  name: "n8n-assistant-2.45.5",
  bytes: SAMPLE_BODY.byteLength,
  tar: { entries: 12, content_bytes: 100, decompressed_bytes: 200 },
  image: { bytes: 4096, digest: `sha256:${"b".repeat(64)}` },
  published_at: 1763380000,
};

type CapturedRequest = {
  method: string;
  url: string;
  headers: Record<string, string | string[] | undefined>;
  body: Buffer;
};

type Answer = {
  status: number;
  body?: unknown;
  headers?: Record<string, string>;
};

describe("shared volumes", () => {
  let server: TestServer | undefined;
  let requests: CapturedRequest[] = [];

  afterEach(async () => {
    await server?.close();
    server = undefined;
    requests = [];
  });

  async function setupClient(
    answer: (attempt: number, req: CapturedRequest) => Answer,
    retry?: RetryOptions,
  ): Promise<SandboxClient> {
    server = await startTestServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (chunk) => chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)));
      req.on("end", () => {
        const captured: CapturedRequest = {
          method: req.method ?? "",
          url: req.url ?? "",
          headers: req.headers,
          body: Buffer.concat(chunks),
        };
        requests.push(captured);
        const reply = answer(requests.length, captured);
        res.writeHead(reply.status, {
          ...(reply.body !== undefined ? { "Content-Type": "application/json" } : {}),
          ...reply.headers,
        });
        res.end(reply.body !== undefined ? JSON.stringify(reply.body) : undefined);
      });
    });

    return new SandboxClient({
      baseUrl: server.baseUrl,
      apiKey: "publisher-key",
      retry: { baseDelayMs: 0, ...retry },
    });
  }

  it("publishes a volume with computed digest, name, Content-Length and maps 201 vs 200", async () => {
    const client = await setupClient((attempt) => ({
      status: attempt === 1 ? 201 : 200,
      body: SAMPLE_WIRE,
    }));

    const createdResult = await client.publishSharedVolume({
      body: SAMPLE_BODY,
      name: "n8n-assistant-2.45.5",
    });

    expect(createdResult).toEqual({
      created: true,
      volume: {
        digest: SAMPLE_DIGEST,
        name: "n8n-assistant-2.45.5",
        bytes: SAMPLE_BODY.byteLength,
        tar: { entries: 12, contentBytes: 100, decompressedBytes: 200 },
        image: { bytes: 4096, digest: `sha256:${"b".repeat(64)}` },
        publishedAt: 1763380000,
      },
    });

    expect(requests).toHaveLength(1);
    expect(requests[0].method).toBe("PUT");
    expect(requests[0].url).toBe(`/shared-volumes/${SAMPLE_DIGEST}?name=n8n-assistant-2.45.5`);
    expect(requests[0].headers["x-api-key"]).toBe("publisher-key");
    expect(requests[0].headers["content-length"]).toBe(String(SAMPLE_BODY.byteLength));
    expect(requests[0].headers["transfer-encoding"]).toBeUndefined();
    expect(requests[0].body.equals(SAMPLE_BODY)).toBe(true);

    // Slice into a larger buffer to verify byteOffset/byteLength handling on Uint8Array.
    const padded = Buffer.concat([Buffer.from("xxxx"), SAMPLE_BODY, Buffer.from("yyyy")]);
    const slice = new Uint8Array(padded.buffer, padded.byteOffset + 4, SAMPLE_BODY.byteLength);

    const existingResult = await client.publishSharedVolume({
      body: slice,
      digest: SAMPLE_DIGEST,
    });
    expect(existingResult.created).toBe(false);
    expect(requests[1].url).toBe(`/shared-volumes/${SAMPLE_DIGEST}`);
    expect(requests[1].body.equals(SAMPLE_BODY)).toBe(true);
  });

  it("rejects before sending when provided digest does not match body", async () => {
    const client = await setupClient(() => ({ status: 201, body: SAMPLE_WIRE }));
    const wrongDigest = `sha256:${"0".repeat(64)}`;

    await expect(
      client.publishSharedVolume({ body: SAMPLE_BODY, digest: wrongDigest }),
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
  ])("retries publish on $label and succeeds", async ({ status, body, headers }) => {
    const client = await setupClient((attempt) =>
      attempt === 1 ? { status, body, headers } : { status: 200, body: SAMPLE_WIRE },
    );

    const result = await client.publishSharedVolume({ body: SAMPLE_BODY });
    expect(result.created).toBe(false);
    expect(requests).toHaveLength(2);
  });

  it("honours Retry-After and stops waiting when aborted", async () => {
    const client = await setupClient(
      () => ({
        status: 409,
        body: { error: "publish in progress", reason: "publish_in_progress" },
        headers: { "Retry-After": "30" },
      }),
      { attempts: 3, baseDelayMs: 0 },
    );

    const controller = new AbortController();
    setTimeout(() => controller.abort(), 30);

    const startedAt = Date.now();
    await expect(
      client.publishSharedVolume({ body: SAMPLE_BODY, signal: controller.signal }),
    ).rejects.toThrow("Request aborted");
    // Proves Retry-After prevented an immediate retry at baseDelayMs: 0, and abort cut it short.
    expect(Date.now() - startedAt).toBeLessThan(5_000);
    expect(requests).toHaveLength(1);
  });

  it("stops retrying after configured attempts and preserves error reason", async () => {
    const client = await setupClient(
      () => ({
        status: 409,
        body: { error: "publish in progress", reason: "publish_in_progress" },
        headers: { "Retry-After": "0" },
      }),
      { attempts: 2 },
    );

    await expect(client.publishSharedVolume({ body: SAMPLE_BODY })).rejects.toMatchObject({
      status: 409,
      reason: "publish_in_progress",
    });
    expect(requests).toHaveLength(3);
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
    "does not retry publish on $status ($expectedReason) and preserves reason",
    async ({ status, body, expectedReason }) => {
      const client = await setupClient(() => ({ status, body }), { attempts: 3 });

      try {
        await client.publishSharedVolume({ body: SAMPLE_BODY });
        throw new Error("Expected publishSharedVolume to throw");
      } catch (error) {
        expect(error).toBeInstanceOf(SandboxServiceError);
        expect(error).toMatchObject({ status, reason: expectedReason });
      }
      expect(requests).toHaveLength(1);
    },
  );

  it("gets, lists (with and without name) and deletes shared volumes", async () => {
    const unnamedWire: SharedVolumeWire = {
      digest: SAMPLE_DIGEST,
      bytes: SAMPLE_BODY.byteLength,
      tar: { entries: 1, content_bytes: 10, decompressed_bytes: 20 },
      published_at: 1763380000,
    };
    const client = await setupClient((_attempt, req) => {
      if (req.method === "GET" && req.url === `/shared-volumes/${SAMPLE_DIGEST}`) {
        return { status: 200, body: unnamedWire };
      }
      if (req.method === "GET" && req.url === "/shared-volumes") {
        return { status: 200, body: [SAMPLE_WIRE, unnamedWire] };
      }
      if (req.method === "GET" && req.url === "/shared-volumes?name=n8n-assistant-2.45.5") {
        return { status: 200, body: [SAMPLE_WIRE] };
      }
      if (req.method === "DELETE" && req.url === `/shared-volumes/${SAMPLE_DIGEST}`) {
        return { status: requests.length === 4 ? 204 : 404, body: { error: "not found" } };
      }
      return { status: 500, body: { error: "unexpected" } };
    });

    const fetched = await client.getSharedVolume(SAMPLE_DIGEST);
    expect(fetched).toEqual({
      digest: SAMPLE_DIGEST,
      bytes: SAMPLE_BODY.byteLength,
      tar: { entries: 1, contentBytes: 10, decompressedBytes: 20 },
      publishedAt: 1763380000,
    });

    const all = await client.listSharedVolumes();
    expect(all).toHaveLength(2);

    const byName = await client.listSharedVolumes({ name: "n8n-assistant-2.45.5" });
    expect(byName).toHaveLength(1);
    expect(byName[0].name).toBe("n8n-assistant-2.45.5");

    await client.deleteSharedVolume(SAMPLE_DIGEST);
    // 404 is treated as success.
    await client.deleteSharedVolume(SAMPLE_DIGEST);
    expect(requests).toHaveLength(5);
  });

  it("rejects malformed digests on getSharedVolume and deleteSharedVolume", async () => {
    const client = await setupClient(() => ({ status: 200, body: SAMPLE_WIRE }));

    await expect(client.getSharedVolume("../sandboxes")).rejects.toThrow(
      "Invalid shared volume digest",
    );
    await expect(client.deleteSharedVolume("sha256:short")).rejects.toThrow(
      "Invalid shared volume digest",
    );
    expect(requests).toHaveLength(0);
  });
});
