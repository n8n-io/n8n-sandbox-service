import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { SandboxClient } from "../src/client.js";
import type { RequestOptions } from "../src/types.js";
import { startTestServer, type TestServer } from "./helpers.js";

const sandboxId = "11111111-1111-4111-8111-111111111111";
const digest = `sha256:${"a".repeat(64)}`;

type Call = (client: SandboxClient, options: RequestOptions) => Promise<unknown>;

const callsByMethod: Record<string, Call> = {
  createSandbox: (client, { signal }) => client.createSandbox({ egress: "public", signal }),
  "createSandbox with an id": (client, { signal }) =>
    client.createSandbox({ id: sandboxId, egress: "public", signal }),
  getSandbox: (client, options) => client.getSandbox(sandboxId, options),
  deleteSandbox: (client, options) => client.deleteSandbox(sandboxId, options),
  deleteCodeSandbox: (client, options) => client.deleteCodeSandbox(sandboxId, options),
  deleteCodeSandboxByName: (client, options) => client.deleteCodeSandboxByName("name", options),
  drainCodeSandboxGroups: (client, options) => client.drainCodeSandboxGroups(["group"], options),
  cancelCodeTask: (client, options) => client.cancelCodeTask(sandboxId, "t_1", options),
  deleteCodeTaskOutputs: (client, options) =>
    client.deleteCodeTaskOutputs(sandboxId, "t_1", options),
  getSharedVolume: (client, options) => client.getSharedVolume(digest, options),
  deleteSharedVolume: (client, options) => client.deleteSharedVolume(digest, options),
  resumeExecution: (client, options) =>
    client.resumeExecution(sandboxId, "exec-1", undefined, options),
  deleteExecution: (client, options) => client.deleteExecution(sandboxId, "exec-1", options),
  readFile: (client, options) => client.readFile(sandboxId, "/a", options),
  writeFile: (client, options) => client.writeFile(sandboxId, "/a", "x", undefined, options),
  writeFiles: (client, options) =>
    client.writeFiles(sandboxId, [{ path: "/a", content: "x" }], options),
  appendFile: (client, options) => client.appendFile(sandboxId, "/a", "x", options),
  deleteFile: (client, { signal }) => client.deleteFile(sandboxId, "/a", { signal }),
  copyFile: (client, options) => client.copyFile(sandboxId, { src: "/a", dest: "/b" }, options),
  moveFile: (client, options) => client.moveFile(sandboxId, { src: "/a", dest: "/b" }, options),
  mkdir: (client, options) => client.mkdir(sandboxId, "/a", undefined, options),
  listFiles: (client, { signal }) => client.listFiles(sandboxId, { signal }),
  stat: (client, options) => client.stat(sandboxId, "/a", options),
};

// Methods whose abort test is in another file, to the path of that file.
const abortTestFilesByMethod: Record<string, string> = {
  exec: "test/abort-signal.test.ts",
  listSharedVolumes: "test/shared-volumes.test.ts",
  publishSharedVolume: "test/shared-volumes.test.ts",
  createCodeSandbox: "test/code-tasks/code-sandboxes.test.ts",
  runCodeTask: "test/code-tasks/code-sandboxes.test.ts",
  downloadCodeTaskOutput: "test/code-tasks/code-sandboxes.test.ts",
};

describe("abort signal coverage", () => {
  const clientMethods = Object.getOwnPropertyNames(SandboxClient.prototype).filter(
    (name) => name !== "constructor",
  );
  // A key such as "createSandbox with an id" covers createSandbox.
  const tableMethods = Object.keys(callsByMethod).map((key) => key.split(" ")[0]);
  const coveredMethods = new Set([...tableMethods, ...Object.keys(abortTestFilesByMethod)]);

  it("has an abort test for every SandboxClient method", () => {
    const uncoveredMethods = clientMethods.filter((method) => !coveredMethods.has(method));

    expect(
      uncoveredMethods,
      `SandboxClient methods without an abort test: ${uncoveredMethods.join(", ")}. ` +
        "Add a row to callsByMethod in sdk/test/abort-signal.test.ts. " +
        "If the abort test is in another file, add the method and that file to abortTestFilesByMethod.",
    ).toEqual([]);
  });

  it("lists only SandboxClient methods", () => {
    const unknownMethods = [...coveredMethods].filter((method) => !clientMethods.includes(method));

    expect(
      unknownMethods,
      `callsByMethod or abortTestFilesByMethod lists names that are not SandboxClient methods: ${unknownMethods.join(", ")}. ` +
        "Remove them, or rename them if the method was renamed.",
    ).toEqual([]);
  });

  // Catches a moved or deleted file. Does not prove that the file has an abort test.
  it("names an existing file that mentions the method", () => {
    const sdkDirectory = resolve(__dirname, "..");
    const wrongEntries = Object.entries(abortTestFilesByMethod)
      .filter(([method, file]) => {
        try {
          return !readFileSync(resolve(sdkDirectory, file), "utf8").includes(method);
        } catch {
          return true;
        }
      })
      .map(([method, file]) => `${method} (${file})`);

    expect(
      wrongEntries,
      `abortTestFilesByMethod names a file that is missing or does not mention the method: ${wrongEntries.join(", ")}. ` +
        "Correct the path (relative to sdk/), or move the method to callsByMethod.",
    ).toEqual([]);
  });
});

describe("abort signal", () => {
  let server: TestServer | undefined;

  afterEach(async () => {
    server?.server.closeAllConnections();
    await server?.close();
    server = undefined;
  });

  it.each(Object.entries(callsByMethod))(
    "stops a %s request in progress and its retries when the signal is aborted",
    async (_method, call) => {
      const abort = new AbortController();
      let requests = 0;
      server = await startTestServer(() => {
        requests += 1;
        // The request gets no response.
        abort.abort();
      });
      const client = new SandboxClient({
        baseUrl: server.baseUrl,
        apiKey: "key",
        retry: { attempts: 3, baseDelayMs: 0 },
      });

      await expect(call(client, { signal: abort.signal })).rejects.toMatchObject({ status: 0 });
      expect(requests).toBe(1);
    },
  );

  it("stops the wait between the repeats of an anonymous createSandbox when the signal is aborted", async () => {
    const abort = new AbortController();
    let requests = 0;
    server = await startTestServer((_request, response) => {
      requests += 1;
      response.writeHead(503, { "Content-Type": "application/json" });
      response.end(JSON.stringify({ error: "at capacity", code: 503, reason: "no_capacity" }));
      abort.abort();
    });
    const client = new SandboxClient({
      baseUrl: server.baseUrl,
      apiKey: "key",
      retry: { attempts: 3, baseDelayMs: 60_000, jitter: false },
    });

    await expect(
      client.createSandbox({ egress: "public", signal: abort.signal }),
    ).rejects.toMatchObject({ status: 0 });
    expect(requests).toBe(1);
  });

  it("stops the wait between the retries of drainCodeSandboxGroups when the signal is aborted", async () => {
    const abort = new AbortController();
    let requests = 0;
    server = await startTestServer((_request, response) => {
      requests += 1;
      response.writeHead(503);
      response.end();
      // Aborts once the drain waits.
      setTimeout(() => abort.abort(), 20);
    });
    const client = new SandboxClient({
      baseUrl: server.baseUrl,
      apiKey: "key",
      retry: { attempts: 3, baseDelayMs: 60_000, jitter: false },
    });

    await expect(
      client.drainCodeSandboxGroups(["group"], { signal: abort.signal }),
    ).rejects.toMatchObject({ status: 0, message: "Request aborted" });
    expect(requests).toBe(1);
  });

  it("fails resumeExecution with an abort error when the signal aborts during the stream", async () => {
    const abort = new AbortController();
    server = await startTestServer((_request, response) => {
      response.writeHead(200, { "Content-Type": "application/x-ndjson" });
      // The stream stays open without an exit event.
      response.write('{"seq":0,"type":"started","exec_id":"exec-1"}\n');
      setTimeout(() => abort.abort(), 20);
    });
    const client = new SandboxClient({ baseUrl: server.baseUrl, apiKey: "key" });

    await expect(
      client.resumeExecution(sandboxId, "exec-1", undefined, { signal: abort.signal }),
    ).rejects.toMatchObject({ status: 0, message: "Request aborted" });
  });

  it("fails exec with an abort error when the signal aborts during the stream", async () => {
    const abort = new AbortController();
    server = await startTestServer((request, response) => {
      if (request.method === "POST") {
        response.writeHead(200, { "Content-Type": "application/x-ndjson" });
        // The stream stays open without an exit event.
        response.write('{"seq":0,"type":"started","exec_id":"exec-1"}\n');
        setTimeout(() => abort.abort(), 20);
        return;
      }
      response.writeHead(204);
      response.end();
    });
    const client = new SandboxClient({ baseUrl: server.baseUrl, apiKey: "key" });

    await expect(
      client.exec(sandboxId, { command: "true", signal: abort.signal }),
    ).rejects.toMatchObject({ status: 0, message: "Request aborted" });
  });

  it("stops the wait between the attempts of exec when the signal is aborted", async () => {
    const abort = new AbortController();
    let abortedAt = 0;
    server = await startTestServer((request, response) => {
      if (request.method === "POST") {
        // A stream without events makes exec wait, then post again.
        response.writeHead(200, { "Content-Type": "application/x-ndjson" });
        response.end();
        // Aborts once exec waits.
        setTimeout(() => {
          abortedAt = Date.now();
          abort.abort();
        }, 20);
        return;
      }
      response.writeHead(204);
      response.end();
    });
    const client = new SandboxClient({ baseUrl: server.baseUrl, apiKey: "key" });

    await expect(
      client.exec(sandboxId, { command: "true", signal: abort.signal }),
    ).rejects.toMatchObject({ status: 0 });
    // The wait between attempts is 250 ms.
    expect(Date.now() - abortedAt).toBeLessThan(150);
  });
});
