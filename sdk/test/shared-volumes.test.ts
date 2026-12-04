import { createHash, randomUUID } from "node:crypto";
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterAll, afterEach, describe, expect, it } from "vitest";
import { SandboxServiceError } from "../src/errors.js";
import { HttpClient } from "../src/http.js";
import { publishSharedVolume } from "../src/shared-volumes.js";
import { startTestServer, type TestServer } from "./helpers.js";

const content = Buffer.from(`a tar ${randomUUID()}`);
const digest = `sha256:${createHash("sha256").update(content).digest("hex")}`;
const name = "code-runtime-n8n-js-2.42.0-arm64";
const wireVolume = {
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

type Answer = { status: number; body: unknown };
type Received = {
  method?: string;
  url?: string;
  headers: NodeJS.Dict<string | string[]>;
  body: Buffer;
};

describe("publishSharedVolume", () => {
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
        const { status, body } = answers[requests.length - 1];
        res.writeHead(status, { "Content-Type": "application/json" });
        res.end(JSON.stringify(body));
      });
    });
    return new HttpClient(server.baseUrl, "key", { baseDelayMs: 0 });
  }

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
